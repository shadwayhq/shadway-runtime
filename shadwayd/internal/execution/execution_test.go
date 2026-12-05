package execution

import "testing"

func TestCredentialRefRoundTrip(t *testing.T) {
	ref := BuildCredentialRef("org_acme", "live", "mnd_123", "mr_456")
	got, err := parseCredentialRef(ref)
	if err != nil {
		t.Fatalf("parseCredentialRef(%q): %v", ref, err)
	}
	if got.OrgID != "org_acme" || got.Mode != "live" || got.MandateID != "mnd_123" || got.ResourceID != "mr_456" {
		t.Errorf("parsed = %+v, want the four fields BuildCredentialRef was given", got)
	}
}

func TestParseCredentialRefRejectsMalformed(t *testing.T) {
	cases := []struct {
		name string
		ref  string
	}{
		{"empty", ""},
		{"wrong scheme", "xyz:1:org:live:mnd:mr"},
		{"wrong version", "mrc:2:org:live:mnd:mr"},
		{"too few fields", "mrc:1:org:live:mnd"},
		{"too many fields", "mrc:1:org:live:mnd:mr:extra"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := parseCredentialRef(tc.ref); err == nil {
				t.Errorf("parseCredentialRef(%q) = nil error, want a rejection", tc.ref)
			}
		})
	}
}

func TestTaskIDFromOperationID(t *testing.T) {
	cases := []struct {
		name     string
		opID     string
		wantTask string
		wantErr  bool
	}{
		{"standard", "exec:tsk_abc:3:1", "tsk_abc", false},
		{"first wake first action", "exec:tsk_abc:0:0", "tsk_abc", false},
		{"invocation", "exec:tsk_abc:inv:inv_01HZY2K3M4N5P6Q7R8S9T0V1", "tsk_abc", false},
		{"not an execution key", "notify:5:tsk_abc:approval", "", true},
		{"missing coordinates", "exec:tsk_abc", "", true},
		{"one coordinate", "exec:tsk_abc:3", "", true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := taskIDFromOperationID(tc.opID)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("taskIDFromOperationID(%q) = %q, nil; want error", tc.opID, got)
				}
				return
			}
			if err != nil {
				t.Fatalf("taskIDFromOperationID(%q): %v", tc.opID, err)
			}
			if got != tc.wantTask {
				t.Errorf("taskID = %q, want %q", got, tc.wantTask)
			}
		})
	}
}

func TestActionFamily(t *testing.T) {
	cases := map[string]string{
		"email.send":          "email",
		"mailbox.read_thread": "mailbox",
		"email":               "email",
		".leading":            ".leading",
	}
	for action, want := range cases {
		if got := actionFamily(action); got != want {
			t.Errorf("actionFamily(%q) = %q, want %q", action, got, want)
		}
	}
}
