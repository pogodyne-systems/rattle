package invariant

import "testing"

func TestEvaluate(t *testing.T) {
	c := Check{StatusIn: []int{400, 422}, JSONNotEquals: map[string]string{"state": "UPDATING"}}
	if r := c.Evaluate(Observation{Status: 422, Body: []byte(`{"state":"IDLE"}`)}); !r.Holds {
		t.Fatalf("should hold: %v", r.Reasons)
	}
	r := c.Evaluate(Observation{Status: 200, Body: []byte(`{"state":"UPDATING"}`)})
	if r.Holds || len(r.Reasons) != 2 {
		t.Fatalf("should be violated twice: %+v", r)
	}
	eq := Check{JSONEquals: map[string]string{"a.b.1": "2"}}
	if r := eq.Evaluate(Observation{Body: []byte(`{"a":{"b":[1,2]}}`)}); !r.Holds {
		t.Fatalf("nested lookup failed: %v", r.Reasons)
	}
	if (Invariant{ID: "x"}).Validate() == nil {
		t.Fatal("empty check must not validate")
	}
}
