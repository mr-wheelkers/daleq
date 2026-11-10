package mcp

import (
	"bytes"
	"strings"
	"testing"

	"github.com/mr-wheelkers/daleq/internal/client"
	"github.com/mr-wheelkers/daleq/internal/store"
)

// Windows tools put a UTF-8 byte order mark in front of piped text; the first request must still parse.
func TestInitializeAfterAByteOrderMark(t *testing.T) {
	in := strings.NewReader("\xef\xbb\xbf" + `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"t","version":"0"}}}` + "\n")
	var out bytes.Buffer
	if err := Serve(client.Client{Paths: store.Paths{Root: t.TempDir()}}, in, &out); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), `"id":1,"result"`) {
		t.Fatalf("initialize after a BOM: %s", out.String())
	}
}
