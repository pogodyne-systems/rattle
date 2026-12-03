package skill

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/pogodyne-systems/rattle/internal/config"
)

func TestLoadExamplePack(t *testing.T) {
	p, err := LoadPack(filepath.Join("..", "..", "examples", "rattle-pack-ota"))
	if err != nil {
		t.Fatal(err)
	}
	if p.Name != "rattle-pack-ota" || len(p.Actors) != 1 {
		t.Fatalf("pack = %+v", p)
	}
	a := p.Actors[0]
	if a.Name != "ota-corrupt-chunk" || len(a.Goals) == 0 || len(a.Invariants) < 3 || a.Skill == "" {
		t.Fatalf("actor = %+v", a)
	}
	if a.Skill[0] == '-' {
		t.Fatal("front matter not stripped")
	}
	if _, ok := a.Invariant("ota-rejects-downgrade"); !ok {
		t.Fatal("invariant lookup failed")
	}
}

func TestResolveLocalAndErrors(t *testing.T) {
	dir := t.TempDir()
	os.Mkdir(filepath.Join(dir, "pack"), 0o755)
	got, err := Resolve(config.ActorRef{Source: "./pack"}, dir, t.TempDir())
	if err != nil || got != filepath.Join(dir, "pack") {
		t.Fatalf("%s %v", got, err)
	}
	if _, err := Resolve(config.ActorRef{Source: "./missing"}, dir, ""); err == nil {
		t.Fatal("missing local path must fail")
	}
	if _, err := Resolve(config.ActorRef{Source: "github.com/x/y"}, dir, ""); err == nil {
		t.Fatal("remote without ref must fail")
	}
	if _, err := Resolve(config.ActorRef{Source: "github.com/x/y", Ref: "--upload-pack=evil"}, dir, t.TempDir()); err == nil {
		t.Fatal("option-like ref must be rejected")
	}
}

func TestInvalidActor(t *testing.T) {
	dir := t.TempDir()
	os.WriteFile(filepath.Join(dir, "actor.yaml"), []byte("name: Bad_Name\n"), 0o644)
	if _, err := LoadActor(dir); err == nil {
		t.Fatal("bad name must fail")
	}
}
