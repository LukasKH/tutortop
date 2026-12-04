package sandbox

import "testing"

// A passing test keeps what it printed; a failing one already shows it in
// its message.
func TestParseGoTestJSONOutput(t *testing.T) {
	stdout := `{"Action":"output","Test":"TestSum","Output":"=== RUN   TestSum\n"}
{"Action":"output","Test":"TestSum/one","Output":"sum 1 2\n"}
{"Action":"output","Test":"TestSum/one","Output":"    --- PASS: TestSum/one (0.00s)\n"}
{"Action":"output","Test":"TestSum","Output":"--- PASS: TestSum (0.00s)\n"}
{"Action":"pass","Test":"TestSum"}
{"Action":"output","Test":"TestQuiet","Output":"--- PASS: TestQuiet (0.00s)\n"}
{"Action":"pass","Test":"TestQuiet"}
{"Action":"output","Test":"TestBad","Output":"got 3\n"}
{"Action":"output","Test":"TestBad","Output":"--- FAIL: TestBad (0.00s)\n"}
{"Action":"fail","Test":"TestBad"}
`
	tests, ok := parseGoTestJSON(stdout, nil)
	if !ok || len(tests) != 3 {
		t.Fatalf("got %+v, %v", tests, ok)
	}
	want := []TestResult{
		{Name: "TestSum", Passed: true, Output: "sum 1 2"},
		{Name: "TestQuiet", Passed: true},
		{Name: "TestBad", Message: "got 3\n--- FAIL: TestBad (0.00s)"},
	}
	for i, w := range want {
		if tests[i] != w {
			t.Errorf("test %d is %+v, want %+v", i, tests[i], w)
		}
	}
}
