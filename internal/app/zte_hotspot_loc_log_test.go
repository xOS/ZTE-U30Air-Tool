package app

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestTrimLogFileToMaxKeepsTailOnLineBoundary(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "wloc.log")
	var lines []string
	for i := 0; i < 400; i++ {
		lines = append(lines, strings.Repeat("x", 200)+" line "+strings.Repeat("y", 200))
	}
	content := strings.Join(lines, "\n") + "\n"
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	const max = 512 << 10
	if err := trimLogFileToMax(path, max); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if len(raw) > int(max)+256 {
		t.Fatalf("trimmed size %d exceeds max %d", len(raw), max)
	}
	if len(raw) == 0 || raw[0] == '\n' {
		t.Fatal("expected trimmed log to start on a line boundary")
	}
	if !strings.Contains(string(raw), "line ") {
		t.Fatal("expected some log lines to remain")
	}
}