// Command mkicns packs PNGs into a macOS .icns file (PNG entries only), so the
// build needs no macOS tool for the icon.
//
//	mkicns -o icon.icns -dir cmd/backpocket-setup/icon -prefix mac-
package main

import (
	"bytes"
	"encoding/binary"
	"flag"
	"fmt"
	"os"
	"path/filepath"
)

// entries maps icns types to the PNG size they hold.
var entries = []struct {
	typ  string
	size int
}{
	{"icp4", 16}, {"icp5", 32}, {"ic11", 32}, {"icp6", 64}, {"ic12", 64},
	{"ic07", 128}, {"ic08", 256}, {"ic13", 256}, {"ic09", 512}, {"ic14", 512}, {"ic10", 1024},
}

func main() {
	out := flag.String("o", "icon.icns", "output file")
	dir := flag.String("dir", ".", "folder with the PNGs")
	prefix := flag.String("prefix", "mac-", "PNG names are <prefix><size>.png")
	flag.Parse()
	var body bytes.Buffer
	for _, e := range entries {
		png, err := os.ReadFile(filepath.Join(*dir, fmt.Sprintf("%s%d.png", *prefix, e.size)))
		if err != nil {
			fmt.Fprintln(os.Stderr, "mkicns:", err)
			os.Exit(1)
		}
		body.WriteString(e.typ)
		_ = binary.Write(&body, binary.BigEndian, uint32(8+len(png)))
		body.Write(png)
	}
	var file bytes.Buffer
	file.WriteString("icns")
	_ = binary.Write(&file, binary.BigEndian, uint32(8+body.Len()))
	file.Write(body.Bytes())
	if err := os.WriteFile(*out, file.Bytes(), 0o644); err != nil {
		fmt.Fprintln(os.Stderr, "mkicns:", err)
		os.Exit(1)
	}
}
