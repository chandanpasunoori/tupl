package conformance

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestCasesLoad(t *testing.T) {
	cases, err := Cases()
	if err != nil || len(cases) == 0 {
		t.Fatalf("%d cases: %v", len(cases), err)
	}
}

// A step that can't fail is refused when the cases load.
func TestValidateRefusesStepsThatCheckNothing(t *testing.T) {
	bad := map[string]string{
		`{"op":"check","resource":"d:1","permission":"p","subject":"u:a"}`:                                            "checks nothing",
		`{"op":"lookup","subject":"u:a","permission":"p","resource_type":"d"}`:                                        "checks nothing",
		`{"op":"check","resource":"d:1","permission":"p","subject":"u:a","want":true,"save":"t"}`:                     "returns no token",
		`{"op":"check","resource":"d:1","permission":"p","subject":"u:a","error":"nope"}`:                             "unknown code",
		`{"op":"check","resource":"d:1","permission":"p","subject":"u:a","error":"invalid_argument","reason":"typo"}`: "unknown reason",
		`{"op":"check","resource":"d:1","permission":"p","subject":"u:a","want":true,"reason":"invalid"}`:             "needs an error",
		`{"op":"grant","relationships":[],"error":"invalid_argument","save":"t"}`:                                     "no want or save",
		`{"op":"chek","want":true}`: "unknown op",
	}
	for step, want := range bad {
		var s Step
		if err := json.Unmarshal([]byte(step), &s); err != nil {
			t.Fatal(err)
		}
		err := validate(Case{Steps: []Step{s}})
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: %v; want an error saying %q", step, err, want)
		}
	}
	if err := validate(Case{Limits: map[string]int{"max-dept": 3}}); err == nil {
		t.Error("a misspelled limit was accepted")
	}
	var ok Step
	_ = json.Unmarshal([]byte(`{"op":"read_schema"}`), &ok)
	if err := validate(Case{Steps: []Step{ok}}); err != nil {
		t.Errorf("read_schema with its default want: %v", err)
	}
}
