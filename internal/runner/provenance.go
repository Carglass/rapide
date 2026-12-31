package runner

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"sort"

	"github.com/Carglass/rapide/internal/capability"
	"github.com/Carglass/rapide/internal/config"
	"github.com/Carglass/rapide/internal/feature"
	"github.com/Carglass/rapide/internal/report"
)

func computeProvenance(cfg *config.Config, scenarios []*feature.Scenario, caps *capability.Manager) *report.Provenance {
	p := &report.Provenance{
		Files: map[string]string{},
	}

	addFile := func(abs string) string {
		data, err := os.ReadFile(abs)
		if err != nil {
			return ""
		}
		h := hashBytes(data)
		p.Files[cfg.Rel(abs)] = h
		return h
	}

	p.ConfigHash = addFile(cfg.Path)
	for _, sf := range cfg.StepFiles {
		addFile(sf)
	}

	featureSeen := map[string]bool{}
	for _, sc := range scenarios {
		if featureSeen[sc.URI] {
			continue
		}
		featureSeen[sc.URI] = true
		abs := sc.URI
		if !filepath.IsAbs(abs) {
			abs = filepath.Join(cfg.ProjectRoot, sc.URI)
		}
		addFile(abs)
	}

	if caps != nil && len(caps.Caps) > 0 {
		p.Capabilities = map[string]report.CapabilityProvenance{}
		for _, c := range caps.Caps {
			p.Capabilities[c.Config.Name] = report.CapabilityProvenance{
				Command:      append([]string(nil), c.Config.Command...),
				Lifecycle:    c.Manifest.Lifecycle,
				ManifestHash: c.Manifest.Hash,
				ScriptHash:   c.ScriptHash,
			}
		}
	}

	// Roll every file and capability digest into one deterministic verifier hash.
	h := sha256.New()
	fileKeys := make([]string, 0, len(p.Files))
	for k := range p.Files {
		fileKeys = append(fileKeys, k)
	}
	sort.Strings(fileKeys)
	for _, k := range fileKeys {
		fmt.Fprintf(h, "file:%s=%s\n", k, p.Files[k])
	}
	if len(p.Capabilities) > 0 {
		capKeys := make([]string, 0, len(p.Capabilities))
		for k := range p.Capabilities {
			capKeys = append(capKeys, k)
		}
		sort.Strings(capKeys)
		for _, k := range capKeys {
			cp := p.Capabilities[k]
			fmt.Fprintf(h, "cap:%s=%s|%s|%s\n", k, cp.Lifecycle, cp.ManifestHash, cp.ScriptHash)
		}
	}
	p.VerifierHash = "sha256:" + hex.EncodeToString(h.Sum(nil))
	return p
}

func hashBytes(b []byte) string {
	sum := sha256.Sum256(b)
	return "sha256:" + hex.EncodeToString(sum[:])
}
