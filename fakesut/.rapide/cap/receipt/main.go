// Command receipt is a project-local rapide capability that fetches and decodes
// fakesut's custom binary/signed order receipts into structured observations.
// It speaks rapide's NDJSON JSON-RPC 2.0 stdio protocol (protocol_version: 1).
package main

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"strconv"
	"strings"
)

type rpcRequest struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      int64           `json:"id"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params"`
}

func main() {
	sc := bufio.NewScanner(os.Stdin)
	sc.Buffer(make([]byte, 64<<10), 1<<20)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" {
			continue
		}
		var req rpcRequest
		if err := json.Unmarshal([]byte(line), &req); err != nil {
			continue
		}
		switch req.Method {
		case "manifest":
			reply(req.ID, map[string]any{
				"protocol_version": 1,
				"name":             "receipt",
				"description":      "Fetches and verifies fakesut's custom signed binary receipts",
				"lifecycle":        "run",
				"actions": []map[string]any{
					{
						"name":        "receipt.inspect",
						"description": "Fetch /orders/{id}/receipt, decode its binary wire format, and verify its HMAC/SHA signature",
						"params": map[string]any{
							"order_id": map[string]any{"type": "string", "required": true, "description": "Order ID"},
							"token":    map[string]any{"type": "string", "required": true, "description": "Bearer token / signing secret"},
						},
						"returns": "{ version: string, order_id: string, customer: string, total: int, status: string, signature_valid: bool }",
					},
				},
			})
		case "reset":
			reply(req.ID, map[string]any{})
		case "shutdown":
			reply(req.ID, map[string]any{})
			return
		case "invoke":
			handleInvoke(req.ID, req.Params)
		default:
			replyErr(req.ID, -32601, "method not found: "+req.Method)
		}
	}
}

func handleInvoke(id int64, raw json.RawMessage) {
	var in struct {
		Action  string         `json:"action"`
		Params  map[string]any `json:"params"`
		Context struct {
			Traceparent  string                    `json:"traceparent"`
			Participants map[string]map[string]any `json:"participants"`
		} `json:"context"`
	}
	if err := json.Unmarshal(raw, &in); err != nil {
		replyErr(id, -32602, err.Error())
		return
	}
	if in.Action != "receipt.inspect" {
		replyErr(id, -32601, "unknown action: "+in.Action)
		return
	}
	orderID := fmt.Sprint(in.Params["order_id"])
	token := fmt.Sprint(in.Params["token"])
	sutURL, _ := in.Context.Participants["sut"]["url"].(string)
	if sutURL == "" {
		replyErr(id, -32000, "sut participant URL not available in context")
		return
	}

	req, err := http.NewRequestWithContext(context.Background(), http.MethodGet, sutURL+"/orders/"+orderID+"/receipt", http.NoBody)
	if err != nil {
		replyErr(id, -32000, err.Error())
		return
	}
	req.Header.Set("Authorization", "Bearer "+token)
	if in.Context.Traceparent != "" {
		req.Header.Set("Traceparent", in.Context.Traceparent)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		replyErr(id, -32000, err.Error())
		return
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		replyErr(id, -32000, err.Error())
		return
	}
	if resp.StatusCode != http.StatusOK {
		replyErr(id, -32000, fmt.Sprintf("receipt endpoint returned HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(body))))
		return
	}

	// Format: RECEIPT|v1|<id>|<customer>|<total>|<status>|<sig>
	parts := strings.Split(strings.TrimSpace(string(body)), "|")
	if len(parts) != 7 || parts[0] != "RECEIPT" {
		replyErr(id, -32000, fmt.Sprintf("malformed receipt wire format: %q", string(body)))
		return
	}
	total, err := strconv.ParseInt(parts[4], 10, 64)
	if err != nil {
		replyErr(id, -32000, "invalid total in receipt: "+err.Error())
		return
	}
	payload := strings.Join(parts[1:6], "|")
	sum := sha256.Sum256([]byte(token + ":" + payload))
	expectedSig := hex.EncodeToString(sum[:8])
	sigValid := parts[6] == expectedSig

	reply(id, map[string]any{
		"observation": map[string]any{
			"version":         parts[1],
			"order_id":        parts[2],
			"customer":        parts[3],
			"total":           total,
			"status":          parts[5],
			"signature":       parts[6],
			"signature_valid": sigValid,
		},
		"events": []map[string]any{
			{"kind": "receipt.decoded", "data": map[string]any{"order_id": parts[2], "version": parts[1], "signature_valid": sigValid}},
		},
		"artifacts": []map[string]any{
			{"name": orderID + "-receipt.bin", "media_type": "application/octet-stream", "base64": base64.StdEncoding.EncodeToString(body)},
		},
		"evidence": map[string]any{
			"receipt":  string(body),
			"expected": expectedSig,
		},
		"coverage": []map[string]any{
			{"surface": "receipt", "id": parts[1]},
		},
	})
}

func reply(id int64, result any) {
	send(map[string]any{"jsonrpc": "2.0", "id": id, "result": result})
}

func replyErr(id int64, code int, msg string) {
	send(map[string]any{"jsonrpc": "2.0", "id": id, "error": map[string]any{"code": code, "message": msg}})
}

func send(msg map[string]any) {
	if err := json.NewEncoder(os.Stdout).Encode(msg); err != nil {
		fmt.Fprintln(os.Stderr, err)
	}
}
