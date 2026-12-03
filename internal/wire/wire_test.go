package wire

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func TestTapeRoundTripAndDrop(t *testing.T) {
	var got []int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, err := io.ReadAll(r.Body)
		got = append(got, len(b))
		if err != nil {
			w.WriteHeader(400)
			return
		}
		w.Write(b)
	}))
	defer srv.Close()
	dir := t.TempDir()
	tape, err := Create(dir, nil, Header{RunID: "r", BaseURL: srv.URL})
	if err != nil {
		t.Fatal(err)
	}
	a := NewHTTPAdapter(5 * time.Second)
	ctx := context.Background()
	ex, err := tape.Do(ctx, a, Meta{Kind: "request"}, Request{Method: "POST", Path: "/echo", Body: []byte("hello"), Delivery: &Delivery{ChunkSize: 2, DelayMS: 1}})
	if err != nil || ex.Response.Status != 200 || string(ex.Response.Body) != "hello" {
		t.Fatalf("chunked: %+v %v", ex.Response, err)
	}
	ex, _ = tape.Do(ctx, a, Meta{Kind: "request"}, Request{Method: "POST", Path: "/echo", Body: []byte("0123456789"), Delivery: &Delivery{ChunkSize: 3, DropAfter: 4}})
	if ex.Response.Error == "" {
		t.Fatalf("drop should surface a transport error, got %+v", ex.Response)
	}
	tape.Close()
	h, exs, err := Load(dir, tape.ID())
	if err != nil || h.BaseURL != srv.URL || len(exs) != 2 || string(exs[0].Request.Body) != "hello" {
		t.Fatalf("load: %+v %d %v", h, len(exs), err)
	}
}

func TestMutationDeterministic(t *testing.T) {
	b := make([]byte, 64)
	n := 10
	m := &Mutation{FlipRandom: 3, Seed: 7, TruncateTo: &n}
	x, _, err := m.Apply(b)
	if err != nil {
		t.Fatal(err)
	}
	y, _, _ := m.Apply(b)
	if string(x) != string(y) || len(x) != 10 {
		t.Fatal("mutation must be deterministic")
	}
	if _, _, err := (&Mutation{FlipOffsets: []int{99}}).Apply(b); err == nil {
		t.Fatal("out of range flip should fail")
	}
}
