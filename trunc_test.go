package main

import (
	"strings"
	"testing"
	"unicode/utf8"
)

func TestClipAndOneLineKeepUTF8(t *testing.T) {
	s := strings.Repeat("é", 300) // 2 bytes each
	for _, n := range []int{1, 2, 3, 199, 201} {
		if c := clip(s, n); !utf8.ValidString(c) {
			t.Fatalf("clip(%d) split a character", n)
		}
		if o := oneLineN(s, n); !utf8.ValidString(o) {
			t.Fatalf("oneLineN(%d) split a character", n)
		}
	}
	if o := oneLineN(strings.Repeat("a", 700), 600); !strings.Contains(o, "[+100 bytes]") {
		t.Fatalf("cut not marked with its size: %q", o[len(o)-20:])
	}
	if o := oneLineN("short\nline", 600); o != "short line" {
		t.Fatal(o)
	}
}

func TestDescribeActionShowsFullCommand(t *testing.T) {
	long := "echo " + strings.Repeat("x", 500)
	if d := describeAction("run_command", map[string]any{"command": long}); !strings.Contains(d, long) {
		t.Fatal("command was cut in the approval detail")
	}
	d := describeAction("write_file", map[string]any{"path": "/tmp/a", "content": strings.Repeat("y", 3000)})
	if !strings.Contains(d, "/tmp/a") || !strings.Contains(d, "3000 bytes") || !strings.Contains(d, "+1500 bytes not shown") {
		t.Fatalf("write_file detail: %q", d[:80])
	}
}

func TestJSONPlainKeepsShellChars(t *testing.T) {
	if got := jsonPlain(map[string]any{"command": "a && b > c"}); got != `{"command":"a && b > c"}` {
		t.Fatal(got)
	}
}
