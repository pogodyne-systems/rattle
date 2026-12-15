package guard

import (
	"errors"
	"testing"

	"github.com/pogodyne-systems/rattle/internal/config"
	"github.com/pogodyne-systems/rattle/internal/wire"
)

func TestGuard(t *testing.T) {
	cfg := config.Guard{Profile: "noisy", AllowHosts: []string{"127.0.0.1:8088"}, AllowMethods: []string{"GET", "PUT"},
		AllowPathPrefix: []string{"/ota", "/status"}, DenyPathPrefix: []string{"/ota/erase"}, MaxBodyBytes: 10}
	g := New(cfg)
	base := "http://127.0.0.1:8088"
	ok := wire.Request{Method: "GET", Path: "/status"}
	if err := g.Check(base, ok, false); err != nil {
		t.Fatal(err)
	}
	cases := map[string]struct {
		base    string
		req     wire.Request
		mutated bool
	}{
		"host":     {"http://10.0.0.1", ok, false},
		"method":   {base, wire.Request{Method: "DELETE", Path: "/status"}, false},
		"abs":      {base, wire.Request{Method: "GET", Path: "http://evil/"}, false},
		"traverse": {base, wire.Request{Method: "GET", Path: "/ota/%2e%2e/x"}, false},
		"prefix":   {base, wire.Request{Method: "GET", Path: "/admin"}, false},
		"deny":     {base, wire.Request{Method: "PUT", Path: "/ota/erase"}, false},
		"size":     {base, wire.Request{Method: "PUT", Path: "/ota/x", Body: make([]byte, 11)}, false},
		"drop":     {base, wire.Request{Method: "PUT", Path: "/ota/x", Body: []byte("a"), Delivery: &wire.Delivery{DropAfter: 1}}, false},
		"hosthdr":  {base, wire.Request{Method: "GET", Path: "/status", Headers: map[string]string{"host": "x"}}, false},
	}
	for name, c := range cases {
		var d *Denied
		if err := g.Check(c.base, c.req, c.mutated); !errors.As(err, &d) {
			t.Errorf("%s: want Denied, got %v", name, err)
		}
	}
	cfg.Profile = "quiet"
	if err := New(cfg).Check(base, wire.Request{Method: "PUT", Path: "/ota/x"}, true); err == nil {
		t.Error("quiet must forbid mutation")
	}
	cfg.Profile = "harsh"
	if err := New(cfg).Check(base, wire.Request{Method: "PUT", Path: "/ota/x", Body: []byte("ab"), Delivery: &wire.Delivery{DropAfter: 1}}, true); err != nil {
		t.Errorf("harsh should allow drop: %v", err)
	}
}
