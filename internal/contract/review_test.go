package contract

import "testing"

func TestReviewContract(t *testing.T) {
	for _, tc := range []struct {
		fields string
		ok     bool
	}{
		{"", true},
		{`,"review":{"provider":"review","on":"close","require":"PASS"}`, true},
		{`,"modules":["review"],"review":{"provider":"checker","on":"close","require":"PASS"}`, true},
		{`,"modules":["review"]`, false},
		{`,"review":null`, false},
		{`,"review":{}`, false},
		{`,"review":{"provider":"../x","on":"close","require":"PASS"}`, false},
		{`,"review":{"provider":"devflow","on":"close","require":"PASS"}`, false},
		{`,"review":{"provider":"review","on":"land","require":"PASS"}`, false},
		{`,"review":{"provider":"review","on":"close","require":"FIX"}`, false},
		{`,"review":{"provider":"review","on":"close","require":"PASS","skip":true}`, false},
	} {
		if _, err := Parse([]byte(`{"flow":1` + tc.fields + `}`)); (err == nil) != tc.ok {
			t.Errorf("%s: %v", tc.fields, err)
		}
	}
}

func TestReviewBlockOn(t *testing.T) {
	for _, tc := range []struct {
		v  string
		ok bool
	}{
		{`["P0","P1","P2"]`, true}, {`["P3","P0","P1","P2"]`, true},
		{`["P0","P1","P2","P4"]`, false}, {`["P1","P2"]`, false}, {`["P0","P1","P2","P2"]`, false}, {`null`, false}, {`[]`, false},
	} {
		if _, err := Parse([]byte(`{"flow":1,"review":{"provider":"review","on":"close","require":"PASS","blockOn":` + tc.v + `}}`)); (err == nil) != tc.ok {
			t.Errorf("%s %v", tc.v, err)
		}
	}
}
