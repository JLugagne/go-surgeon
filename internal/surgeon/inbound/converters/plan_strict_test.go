package converters

import "testing"

func TestToDomainPlan_RejectsTrailingData(t *testing.T) {
	if _, err := ToDomainPlan([]byte(`{"actions":[{"action":"delete_func","file":"a.go","identifier":"F"}]} garbage`), FormatJSON); err == nil {
		t.Fatal("expected error for trailing JSON data")
	}
	if _, err := ToDomainPlan([]byte(`{"actions":[{"action":"delete_func","file":"a.go","identifier":"F"}]}{"actions":[]}`), FormatJSON); err == nil {
		t.Fatal("expected error for second JSON document")
	}
	yamlTwoDocs := "actions:\n  - action: delete_func\n    file: a.go\n    identifier: F\n---\nactions: []\n"
	if _, err := ToDomainPlan([]byte(yamlTwoDocs), FormatYAML); err == nil {
		t.Fatal("expected error for trailing YAML document")
	}
}

func TestToDomainPlan_StrictBool(t *testing.T) {
	cases := []struct {
		name string
		data string
		fmt  string
		ok   bool
	}{
		{"json true", `{"actions":[{"action":"update_func","file":"a.go","identifier":"F","content":"x","strip_doc":true}]}`, FormatJSON, true},
		{"json quoted TRUE", `{"actions":[{"action":"update_func","file":"a.go","identifier":"F","content":"x","strip_doc":"TRUE"}]}`, FormatJSON, true},
		{"json numeric 1", `{"actions":[{"action":"update_func","file":"a.go","identifier":"F","content":"x","strip_doc":1}]}`, FormatJSON, false},
		{"yaml true", "actions:\n  - action: update_func\n    file: a.go\n    identifier: F\n    content: x\n    with_test: true\n", FormatYAML, true},
		{"yaml string true", "actions:\n  - action: update_func\n    file: a.go\n    identifier: F\n    content: x\n    with_test: \"true\"\n", FormatYAML, true},
		{"yaml int 1", "actions:\n  - action: update_func\n    file: a.go\n    identifier: F\n    content: x\n    with_test: 1\n", FormatYAML, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := ToDomainPlan([]byte(tc.data), tc.fmt)
			if tc.ok && err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if !tc.ok && err == nil {
				t.Fatal("expected an error")
			}
		})
	}
}
