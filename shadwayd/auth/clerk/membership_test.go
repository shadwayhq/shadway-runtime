package clerkauth

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestOrganizationMember(t *testing.T) {
	cases := []struct {
		name    string
		status  int
		body    string
		want    bool
		wantErr bool
	}{
		{name: "member", status: http.StatusOK, body: `{"data":[{"id":"orgmem_1"}],"total_count":1}`, want: true},
		{name: "not a member", status: http.StatusOK, body: `{"data":[],"total_count":0}`},
		{name: "organization gone", status: http.StatusNotFound, body: `{}`},
		{name: "clerk down", status: http.StatusBadGateway, body: `{}`, wantErr: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/v1/organizations/org_1/memberships" || r.URL.Query().Get("user_id") != "user_1" {
					t.Errorf("request = %s, want org_1 memberships filtered to user_1", r.URL)
				}
				if r.Header.Get("Authorization") != "Bearer sk_test" {
					t.Errorf("missing secret key")
				}
				w.WriteHeader(tc.status)
				_, _ = w.Write([]byte(tc.body))
			}))
			defer server.Close()
			previous := clerkAPI
			clerkAPI = server.URL
			defer func() { clerkAPI = previous }()

			got, err := OrganizationMember(context.Background(), "sk_test", "org_1", "user_1")
			if (err != nil) != tc.wantErr {
				t.Fatalf("err = %v, wantErr %v", err, tc.wantErr)
			}
			if got != tc.want {
				t.Fatalf("member = %v, want %v", got, tc.want)
			}
		})
	}
}
