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
