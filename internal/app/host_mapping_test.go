package app

import (
	"context"
	"os"
	"path/filepath"
	"reflect"
	"testing"
)

func TestHostMappingEdits(t *testing.T) {
	m := hostMappings{path: filepath.Join(t.TempDir(), "dns-hosts")}
	ctx := context.Background()
	initial, err := m.route(ctx, object{})
	if err != nil {
		t.Fatal(err)
	}
	form := object{"action": "save", "revision": initial["revision"], "records": []any{
		object{"domain": " NAS.Home.ARPA. ", "ip": "192.168.5.10"},
		object{"domain": "nas.home.arpa", "ip": "FD00:0::10"},
	}}
	updated, err := m.route(ctx, form)
	if err != nil {
		t.Fatal(err)
	}
	want := []hostMapping{{"nas.home.arpa", "192.168.5.10"}, {"nas.home.arpa", "fd00::10"}}
	if !reflect.DeepEqual(updated["records"], want) {
		t.Fatalf("records = %#v", updated["records"])
	}
	if _, err := m.route(ctx, form); err == nil {
		t.Fatal("accepted an outdated revision")
	}
	form["revision"] = updated["revision"]
	form["records"] = []any{}
	empty, err := m.route(ctx, form)
	if err != nil || !reflect.DeepEqual(empty["records"], []hostMapping{}) {
		t.Fatalf("could not remove entries: %#v (%v)", empty, err)
	}
	if raw, err := os.ReadFile(m.path); err != nil || string(raw) != hostMapProbeLine {
		t.Fatalf("hosts file = %q (%v)", raw, err)
	}
}

func TestHostMappingRejectsInvalidRecords(t *testing.T) {
	for _, input := range []hostMapping{
		{"", "192.0.2.1"}, {"http://nas.example", "192.0.2.1"}, {"*.example", "192.0.2.1"},
		{"a.example\n1.2.3.4 another.example", "192.0.2.1"}, {hostMapProbe, "192.0.2.1"},
		{"nas.example", "fe80::a%ap0"}, {"nas.example", "224.0.0.1"},
	} {
		if _, err := canonicalHostMapping(input.Domain, input.IP); err == nil {
			t.Fatalf("accepted %#v", input)
		}
	}
}
