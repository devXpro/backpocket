package main

import (
	"bytes"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/devXpro/backpocket/internal/update"
)

func call(t *testing.T, stdin string, args ...string) (string, string, error) {
	t.Helper()
	var out, errOut bytes.Buffer
	err := run(args, strings.NewReader(stdin), &out, &errOut)
	return out.String(), errOut.String(), err
}

func TestKeygenSignVerify(t *testing.T) {
	seed, pubOut, err := call(t, "", "keygen")
	if err != nil {
		t.Fatal(err)
	}
	pub := strings.TrimSpace(pubOut)
	if got, _, err := call(t, seed, "pubkey"); err != nil || strings.TrimSpace(got) != pub {
		t.Fatalf("pubkey %q, keygen said %q (%v)", got, pub, err)
	}
	if strings.Contains(pubOut, strings.TrimSpace(seed)) {
		t.Fatal("keygen printed the seed next to the public key")
	}

	dir := t.TempDir()
	bin, launcher := filepath.Join(dir, update.BinaryAsset), filepath.Join(dir, update.LauncherAsset)
	for path, body := range map[string]string{bin: "binary", launcher: "#!/bin/sh\n"} {
		if err := os.WriteFile(path, []byte(body), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	manifest, _, err := call(t, "", "manifest", "-version", "1.0.1-beta.1", "-channel", "beta", "-date", "2026-12-24T10:00:00Z",
		"-commit", "abc1234", "-notes", "https://github.com/devXpro/backpocket/releases/tag/v1.0.1-beta.1", bin, launcher)
	if err != nil {
		t.Fatal(err)
	}
	var m update.Manifest
	if err := json.Unmarshal([]byte(manifest), &m); err != nil || m.Version != "1.0.1-beta.1" || len(m.Files) != 2 || m.Files[0].Size != 6 ||
		len(m.Models) != 1 || m.Models[0] != "MU5250" {
		t.Fatalf("manifest %s (%v)", manifest, err)
	}
	mf := filepath.Join(dir, update.ManifestAsset)
	if err := os.WriteFile(mf, []byte(manifest), 0o644); err != nil {
		t.Fatal(err)
	}
	sig, _, err := call(t, seed, "sign", mf)
	if err != nil {
		t.Fatal(err)
	}
	sf := filepath.Join(dir, update.SignatureAsset)
	if err := os.WriteFile(sf, []byte(sig), 0o644); err != nil {
		t.Fatal(err)
	}
	if out, _, err := call(t, "", "verify", mf, sf, pub); err != nil || !strings.HasPrefix(out, "ok: 1.0.1-beta.1 (beta)") {
		t.Errorf("verify with the key: %q %v", out, err)
	}
	// The built-in keys are the placeholder here: the release script stops on this.
	if _, _, err := call(t, "", "verify", mf, sf); err == nil || !strings.Contains(err.Error(), "placeholder") {
		t.Errorf("verify against the placeholder: %v", err)
	}
	if err := os.WriteFile(mf, []byte(strings.Replace(manifest, "abc1234", "abc1235", 1)), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, _, err := call(t, "", "verify", mf, sf, pub); err == nil {
		t.Error("a changed manifest verified")
	}
	for _, bad := range []string{"", "not base64", "c2hvcnQ="} {
		if _, _, err := call(t, bad, "sign", mf); err == nil || strings.Contains(err.Error(), bad) && bad != "" {
			t.Errorf("seed %q: %v", bad, err)
		}
	}
	if _, _, err := call(t, "", "manifest", "-version", "1.0", "-notes", "https://x", bin, launcher); err == nil {
		t.Error("a bad version must not make a manifest")
	}
}

// Review finding 15: the seed goes only into a pipe, never to a terminal or a file.
func TestKeygenWritesTheSeedOnlyToAPipe(t *testing.T) {
	file, err := os.Create(filepath.Join(t.TempDir(), "seed"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = file.Close() }()
	var errOut bytes.Buffer
	if err := run([]string{"keygen"}, strings.NewReader(""), file, &errOut); err == nil || !strings.Contains(err.Error(), "not a pipe") {
		t.Errorf("keygen into a file: %v", err)
	}
	if st, _ := file.Stat(); st.Size() != 0 || errOut.Len() != 0 {
		t.Error("keygen wrote something although it refused")
	}
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = r.Close() }()
	if err := run([]string{"keygen"}, strings.NewReader(""), w, &errOut); err != nil {
		t.Errorf("keygen into a pipe: %v", err)
	}
	_ = w.Close()
	seed, _ := io.ReadAll(r)
	if got, _, err := call(t, string(seed), "pubkey"); err != nil || strings.TrimSpace(got) != strings.TrimSpace(errOut.String()) {
		t.Errorf("the piped seed does not give the printed public key: %v", err)
	}
}
