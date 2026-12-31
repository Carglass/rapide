// Command fakesut is a small orders service that rapide's own tests run
// scenarios against. Each bug switch breaks one behaviour, so the tests can
// prove that rapide catches it and explains it.
//
//	PORT                 port to listen on (default 8080)
//	FAKESUT_TOKEN        bearer token clients must send (default "secret")
//	FAKESUT_BUGS         comma-separated bug switches, see the bugs map
//	FAKESUT_CONFIRM      delay before an order is confirmed (default 300ms)
//	FAKESUT_WEBHOOK_URL  optional URL notified when an order is confirmed
package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"log"
	"maps"
	"net/http"
	"os"
	"slices"
	"strings"
	"sync"
	"time"
)

// bugs returns every switch and what it breaks.
func bugs() map[string]string {
	return map[string]string{
		"wrong-status":  "POST /orders answers 200 instead of 201",
		"wrong-total":   "the total ignores one item",
		"never-confirm": "orders stay pending",
		"cancel-twice":  "cancelling a cancelled order succeeds",
		"skip-auth":     "requests without a token are accepted",
		"bad-receipt":   "signed order receipts carry an invalid signature",
		"skip-webhook":  "order confirmation does not send the outbound webhook",
		"crash":         "the process exits before listening",
	}
}

func price(sku string) (cents int64, known bool) {
	switch sku {
	case "book":
		return 1200, true
	case "pen":
		return 150, true
	default:
		return 0, false
	}
}

type order struct {
	ID       string `json:"id"`
	Customer string `json:"customer"`
	SKU      string `json:"sku"`
	Qty      int64  `json:"qty"`
	Total    int64  `json:"total"`
	Status   string `json:"status"`
}

type server struct {
	token      string
	webhookURL string
	bugs       map[string]bool
	confirm    time.Duration

	mu     sync.Mutex
	next   int
	orders map[string]*order
}

func main() {
	log.SetFlags(0)
	log.SetPrefix("fakesut: ")
	s := &server{
		token:      env("FAKESUT_TOKEN", "secret"),
		webhookURL: os.Getenv("FAKESUT_WEBHOOK_URL"),
		bugs:       map[string]bool{},
		orders:     map[string]*order{},
	}
	for b := range strings.SplitSeq(os.Getenv("FAKESUT_BUGS"), ",") {
		if b = strings.TrimSpace(b); b == "" {
			continue
		}
		if _, ok := bugs()[b]; !ok {
			log.Fatalf("unknown bug switch %q; known switches: %s", b, strings.Join(slices.Sorted(maps.Keys(bugs())), " "))
		}
		s.bugs[b] = true
	}
	confirm, err := time.ParseDuration(env("FAKESUT_CONFIRM", "300ms"))
	if err != nil {
		log.Fatalf("FAKESUT_CONFIRM: %v", err)
	}
	s.confirm = confirm
	if s.bugs["crash"] {
		log.Print("starting")
		log.Fatal("crashing on purpose (bug switch: crash)")
	}

	mux := http.NewServeMux()
	mux.HandleFunc("GET /health", func(w http.ResponseWriter, _ *http.Request) {
		reply(w, http.StatusOK, map[string]any{"ok": true})
	})
	mux.HandleFunc("POST /orders", s.auth(s.create))
	mux.HandleFunc("GET /orders", s.auth(s.list))
	mux.HandleFunc("GET /orders/{id}", s.auth(s.get))
	mux.HandleFunc("GET /orders/{id}/receipt", s.auth(s.receipt))
	mux.HandleFunc("POST /orders/{id}/cancel", s.auth(s.cancel))

	addr := "127.0.0.1:" + env("PORT", "8080")
	log.Printf("listening on %s", addr)
	srv := &http.Server{Addr: addr, Handler: mux, ReadHeaderTimeout: 5 * time.Second}
	log.Fatal(srv.ListenAndServe())
}

func (s *server) auth(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !s.bugs["skip-auth"] && r.Header.Get("Authorization") != "Bearer "+s.token {
			reply(w, http.StatusUnauthorized, map[string]any{"error": "missing or wrong bearer token"})
			return
		}
		next(w, r)
	}
}

func (s *server) create(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Customer string `json:"customer"`
		SKU      string `json:"sku"`
		Qty      int64  `json:"qty"`
	}
	if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
		reply(w, http.StatusBadRequest, map[string]any{"error": "invalid JSON: " + err.Error()})
		return
	}
	cents, known := price(in.SKU)
	switch {
	case in.Customer == "":
		reply(w, http.StatusUnprocessableEntity, map[string]any{"error": "customer is required"})
		return
	case in.Qty <= 0:
		reply(w, http.StatusUnprocessableEntity, map[string]any{"error": "qty must be positive"})
		return
	case !known:
		reply(w, http.StatusUnprocessableEntity, map[string]any{"error": "unknown sku: " + in.SKU})
		return
	}
	qty := in.Qty
	if s.bugs["wrong-total"] {
		qty--
	}
	s.mu.Lock()
	s.next++
	o := &order{ID: fmt.Sprintf("ord-%d", s.next), Customer: in.Customer, SKU: in.SKU, Qty: in.Qty, Total: cents * qty, Status: "pending"}
	s.orders[o.ID] = o
	created := *o
	s.mu.Unlock()

	traceparent := r.Header.Get("Traceparent")
	if !s.bugs["never-confirm"] {
		ctx := context.WithoutCancel(r.Context()) // The webhook outlives this request.
		time.AfterFunc(s.confirm, func() {
			s.mu.Lock()
			confirmed := false
			if o.Status == "pending" {
				o.Status = "confirmed"
				confirmed = true
			}
			snap := *o
			s.mu.Unlock()
			if confirmed && s.webhookURL != "" && !s.bugs["skip-webhook"] {
				s.sendWebhook(ctx, snap, traceparent)
			}
		})
	}
	status := http.StatusCreated
	if s.bugs["wrong-status"] {
		status = http.StatusOK
	}
	reply(w, status, created)
}

func (s *server) sendWebhook(ctx context.Context, o order, traceparent string) {
	payload, err := json.Marshal(struct {
		Event    string `json:"event"`
		OrderID  string `json:"order_id"`
		Customer string `json:"customer"`
		Total    int64  `json:"total"`
	}{"order.confirmed", o.ID, o.Customer, o.Total})
	if err != nil {
		log.Printf("webhook: %v", err)
		return
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, s.webhookURL, bytes.NewReader(payload))
	if err != nil {
		return
	}
	req.Header.Set("Content-Type", "application/json")
	if traceparent != "" {
		req.Header.Set("Traceparent", traceparent)
	}
	client := &http.Client{Timeout: 2 * time.Second}
	resp, err := client.Do(req)
	if err == nil {
		resp.Body.Close()
	}
}

func (s *server) get(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	o, ok := s.orders[r.PathValue("id")]
	var snapshot order
	if ok {
		snapshot = *o
	}
	s.mu.Unlock()
	if !ok {
		reply(w, http.StatusNotFound, map[string]any{"error": "no such order"})
		return
	}
	reply(w, http.StatusOK, snapshot)
}

// receipt returns a custom pipe-delimited signed receipt (application/octet-stream)
// that a project-local capability decodes and verifies into a structured observation.
func (s *server) receipt(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	o, ok := s.orders[r.PathValue("id")]
	var snap order
	if ok {
		snap = *o
	}
	s.mu.Unlock()
	if !ok {
		reply(w, http.StatusNotFound, map[string]any{"error": "no such order"})
		return
	}
	payload := fmt.Sprintf("v1|%s|%s|%d|%s", snap.ID, snap.Customer, snap.Total, snap.Status)
	sum := sha256.Sum256([]byte(s.token + ":" + payload))
	sig := hex.EncodeToString(sum[:8])
	if s.bugs["bad-receipt"] {
		sig = "0000000000000000"
	}
	w.Header().Set("Content-Type", "application/octet-stream")
	w.WriteHeader(http.StatusOK)
	_, _ = fmt.Fprintf(w, "RECEIPT|%s|%s", payload, sig)
}

func (s *server) list(w http.ResponseWriter, r *http.Request) {
	customer := r.URL.Query().Get("customer")
	s.mu.Lock()
	out := []order{}
	for i := 1; i <= s.next; i++ {
		if o := s.orders[fmt.Sprintf("ord-%d", i)]; o != nil && (customer == "" || o.Customer == customer) {
			out = append(out, *o)
		}
	}
	s.mu.Unlock()
	reply(w, http.StatusOK, map[string]any{"orders": out})
}

func (s *server) cancel(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	o, ok := s.orders[r.PathValue("id")]
	if !ok {
		reply(w, http.StatusNotFound, map[string]any{"error": "no such order"})
		return
	}
	if o.Status == "cancelled" && !s.bugs["cancel-twice"] {
		reply(w, http.StatusConflict, map[string]any{"error": "order already cancelled"})
		return
	}
	o.Status = "cancelled"
	reply(w, http.StatusOK, *o)
}

func reply(w http.ResponseWriter, status int, body any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	if err := json.NewEncoder(w).Encode(body); err != nil {
		log.Printf("reply: %v", err)
	}
}

func env(name, def string) string {
	if v := os.Getenv(name); v != "" {
		return v
	}
	return def
}
