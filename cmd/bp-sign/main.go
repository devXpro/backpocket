// Command bp-sign makes and signs Backpocket's release manifests
// (RELEASING.md). The private key is an ed25519 seed in base64; it is read
// from stdin only, never written to a file and never printed, except by
// keygen to a stdout that is not a terminal.
//
//	bp-sign keygen                 new key: the seed to stdout, a pipe only; the public key to stderr
//	bp-sign pubkey < seed          the public key of a seed
//	bp-sign manifest -version V -channel C -date D [-commit X] -notes URL FILE...
//	                               manifest.json for the files (their names, sha256 and sizes)
//	bp-sign sign FILE < seed       manifest.json.sig for FILE
//	bp-sign verify FILE SIG [KEY...]
//	                               checks SIG against the keys built into Backpocket (or KEY...)
package main

import (
	"bytes"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/devXpro/backpocket/internal/device"
	"github.com/devXpro/backpocket/internal/update"
)

func main() {
	if err := run(os.Args[1:], os.Stdin, os.Stdout, os.Stderr); err != nil {
		fmt.Fprintln(os.Stderr, "bp-sign:", err)
		os.Exit(1)
	}
}

func run(args []string, stdin io.Reader, stdout, stderr io.Writer) error {
	if len(args) == 0 {
		return errors.New("usage: bp-sign keygen|pubkey|manifest|sign|verify (see RELEASING.md)")
	}
	switch args[0] {
	case "keygen":
		return keygen(stdout, stderr)
	case "pubkey":
		key, err := readSeed(stdin)
		if err != nil {
			return err
		}
		_, err = fmt.Fprintln(stdout, base64.StdEncoding.EncodeToString(key.Public().(ed25519.PublicKey)))
		return err
	case "manifest":
		return manifest(args[1:], stdout)
	case "sign":
		if len(args) != 2 {
			return errors.New("usage: bp-sign sign FILE < seed")
		}
		key, err := readSeed(stdin)
		if err != nil {
			return err
		}
		body, err := os.ReadFile(args[1])
		if err != nil {
			return err
		}
		_, err = stdout.Write(update.Sign(body, key))
		return err
	case "verify":
		return verify(args[1:], stdout)
	}
	return fmt.Errorf("unknown command %q", args[0])
}

// keygen writes the seed to stdout only when that is a pipe (into the
// Keychain), never to a terminal or a file, and the public key to stderr.
func keygen(stdout, stderr io.Writer) error {
	if f, ok := stdout.(*os.File); ok {
		if st, err := f.Stat(); err != nil || st.Mode()&os.ModeNamedPipe == 0 {
			return errors.New("stdout is not a pipe: pipe the seed into the Keychain (RELEASING.md); it must never be shown or stored in a file")
		}
	}
	pub, key, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return err
	}
	if _, err := fmt.Fprintln(stdout, base64.StdEncoding.EncodeToString(key.Seed())); err != nil {
		return err
	}
	_, err = fmt.Fprintln(stderr, base64.StdEncoding.EncodeToString(pub))
	return err
}

// readSeed reads a base64 ed25519 seed (the Keychain item) from stdin.
func readSeed(stdin io.Reader) (ed25519.PrivateKey, error) {
	b, err := io.ReadAll(io.LimitReader(stdin, 1024))
	if err != nil {
		return nil, err
	}
	seed, err := base64.StdEncoding.DecodeString(string(bytes.TrimSpace(b)))
	if err != nil || len(seed) != ed25519.SeedSize {
		return nil, errors.New("stdin is not a base64 ed25519 seed") // never echo what was read
	}
	return ed25519.NewKeyFromSeed(seed), nil
}

func manifest(args []string, stdout io.Writer) error {
	fs := flag.NewFlagSet("manifest", flag.ContinueOnError)
	m := update.Manifest{Models: []string{device.SupportedModel}}
	fs.StringVar(&m.Version, "version", "", "the release version, 1.2.3 or 1.2.3-beta.1")
	fs.StringVar(&m.Channel, "channel", update.Stable, "stable or beta")
	fs.StringVar(&m.Date, "date", "", "RFC 3339 date (the commit's, for a reproducible manifest)")
	fs.StringVar(&m.Commit, "commit", "", "the short git commit")
	fs.StringVar(&m.NotesURL, "notes", "", "the release notes URL")
	if err := fs.Parse(args); err != nil {
		return err
	}
	for _, path := range fs.Args() {
		b, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		sum := sha256.Sum256(b)
		m.Files = append(m.Files, update.File{Name: filepath.Base(path), SHA256: hex.EncodeToString(sum[:]), Size: int64(len(b))})
	}
	body, err := json.MarshalIndent(m, "", "  ")
	if err != nil {
		return err
	}
	body = append(body, '\n')
	// The same checks a router runs, with a throwaway key: a bad manifest fails here, not on the routers.
	_, key, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return err
	}
	if _, err := update.Verify(body, update.Sign(body, key), []ed25519.PublicKey{key.Public().(ed25519.PublicKey)}); err != nil {
		return err
	}
	_, err = stdout.Write(body)
	return err
}

func verify(args []string, stdout io.Writer) error {
	if len(args) < 2 {
		return errors.New("usage: bp-sign verify FILE SIG [KEY...]")
	}
	keys := update.TrustedKeys
	if len(args) > 2 {
		keys = args[2:]
	}
	parsed, err := update.ParseKeys(keys)
	if err != nil {
		return err
	}
	body, err := os.ReadFile(args[0])
	if err != nil {
		return err
	}
	sig, err := os.ReadFile(args[1])
	if err != nil {
		return err
	}
	m, err := update.Verify(body, sig, parsed)
	if err != nil {
		if errors.Is(err, update.ErrSignature) && len(args) == 2 && slices.Equal(keys, []string{update.PlaceholderKey}) {
			return errors.New("the built-in keys hold only the placeholder: put the release key in internal/update/keys.go")
		}
		return err
	}
	_, err = fmt.Fprintf(stdout, "ok: %s (%s), %d files, %d bytes; trusted keys: %s\n", m.Version, m.Channel, len(m.Files), m.Size(), strings.Join(keys, ", "))
	return err
}
