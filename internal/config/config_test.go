package config

import (
	"os"
	"path/filepath"
	"testing"
)

func TestTemplateLoads(t *testing.T) {
	p := filepath.Join(t.TempDir(), "rattle.yaml")
	os.WriteFile(p, []byte(Template), 0o644)
	c, err := Load(p)
	if err != nil {
		t.Fatal(err)
	}
	if c.Budget.MaxTurns != 15 || c.Guard.Profile != "noisy" || c.Target.Reset == nil || len(c.Actors) != 1 {
		t.Fatalf("cfg = %+v", c)
	}
	if c.Path(c.Store.DB) != filepath.Join(filepath.Dir(p), ".rattle/rattle.db") {
		t.Fatal(c.Path(c.Store.DB))
	}
}

func TestValidate(t *testing.T) {
	c := &Config{Target: Target{BaseURL: "not a url"}, Guard: Guard{Profile: "loud"}}
	c.ApplyDefaults()
	if err := c.Validate(); err == nil {
		t.Fatal("want errors")
	}
}
