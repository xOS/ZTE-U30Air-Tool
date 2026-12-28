package app

import (
	"os"
	"testing"
)

func TestZTEFilesDevice(t *testing.T) {
	if os.Getenv("ZTE_DEVICE_TEST") != "1" || os.Geteuid() != 0 || !isU30Air(systemCommand) {
		t.Skip("requires authorized U30 Air")
	}
	m := zteFiles{}
	for _, v := range m.roots() {
		t.Run(v.id, func(t *testing.T) {
			root, err := m.open(v.id)
			if err != nil {
				t.Fatal(err)
			}
			defer root.Close()
			dir, err := os.MkdirTemp(v.dir, ".zte-test-")
			if err != nil {
				t.Fatal(err)
			}
			defer func() {
				if err := os.RemoveAll(dir); err != nil {
					t.Error(err)
				}
			}()
			zteCheckFiles(t, dir)
		})
	}
}
