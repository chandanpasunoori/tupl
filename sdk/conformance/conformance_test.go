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
		`{"op":"chek","want":true}`:                                      "unknown op",
		`{"op":"compared"}`:                                              "give want",
		`{"op":"compared","error":"internal"}`:                           "give want",
		`{"op":"check_all","checks":[],"want":[],"legacy_allowed":true}`: "legacy_allowed goes on a check",
		`{"op":"read","filter":{},"want":[],"context":{"a":"b"}}`:        "context goes on a check",
		`{"op":"check","resource":"d:1","permission":"p","subject":"u:a","want":false,"missing":["a"]}`: "missing goes on a check whose want is",
		`{"op":"check","resource":"d:1","permission":"p","subject":"u:a","want":"maybe"}`:               "want is true, false or",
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

// The compared op sums the counter over every label but outcome, and
// leaves out outcomes with no checks.
func TestComparedCounts(t *testing.T) {
	text := `# HELP tupl_compared_checks_total Checks that carried another system's decision.
# TYPE tupl_compared_checks_total counter
tupl_compared_checks_total{outcome="agree",permission="view",resource_type="document"} 2
tupl_compared_checks_total{outcome="agree",permission="edit",resource_type="document"} 1
tupl_compared_checks_total{outcome="error",permission="",resource_type=""} 1
tupl_compared_checks_total{outcome="tupl_allows",permission="view",resource_type="folder"} 0
tupl_checks_total{result="allowed"} 7
`
	got, err := comparedCounts(text)
	if err != nil {
		t.Fatal(err)
	}
	b, _ := json.Marshal(got)
	if string(b) != `{"agree":3,"error":1}` {
		t.Fatalf("got %s; want {\"agree\":3,\"error\":1}", b)
	}
	if _, err := comparedCounts("tupl_compared_checks_total{permission=\"view\"} 1\n"); err == nil {
		t.Error("a line without an outcome was accepted")
	}
}
