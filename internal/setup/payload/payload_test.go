package payload

import (
	"testing"
	"testing/fstest"
)

func TestStubLoads(t *testing.T) {
	p, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if !p.Dev || p.Version != "0.0.0-dev" || len(p.Binary) == 0 || len(p.StartSh) == 0 {
		t.Fatalf("stub %+v", p)
	}
}

func TestTamperedPayloadRejected(t *testing.T) {
	m := `{"version":"1.0.0","files":[{"name":"backpocket-linux-arm64","sha256":"00","size":1},{"name":"start.sh","sha256":"00","size":1}]}`
	fsys := fstest.MapFS{
		"manifest.json":          {Data: []byte(m)},
		"backpocket-linux-arm64": {Data: []byte("x")},
		"start.sh":               {Data: []byte("y")},
	}
	if _, err := FromFS(fsys); err == nil {
		t.Fatal("a tampered payload passed")
	}
}
