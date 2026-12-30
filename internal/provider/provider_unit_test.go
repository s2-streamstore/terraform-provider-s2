package provider

import (
	"testing"

	"github.com/s2-streamstore/s2-sdk-go/s2"
)

func TestClientEndpoints(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name           string
		account, basin string
		want           *s2.Endpoints
	}{
		{name: "unset"},
		{
			name:    "account only",
			account: "private.example.com",
			want:    &s2.Endpoints{Account: "private.example.com", Basin: "{basin}.b.s2.dev"},
		},
		{
			name:  "basin only",
			basin: "{basin}.b.example.com",
			want:  &s2.Endpoints{Account: "a.s2.dev", Basin: "{basin}.b.example.com"},
		},
		{
			name:    "explicit API path",
			account: "http://127.0.0.1:8080/v1",
			basin:   "http://127.0.0.1:8080/v1/",
			want:    &s2.Endpoints{Account: "http://127.0.0.1:8080", Basin: "http://127.0.0.1:8080"},
		},
		{
			name:    "local endpoints default to http",
			account: "localhost:8080",
			basin:   "127.0.0.1:8080/v1",
			want:    &s2.Endpoints{Account: "http://localhost:8080", Basin: "http://127.0.0.1:8080"},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got := clientEndpoints(tc.account, tc.basin)
			if (got == nil) != (tc.want == nil) || (got != nil && *got != *tc.want) {
				t.Fatalf("clientEndpoints() = %+v, want %+v", got, tc.want)
			}
			if _, err := s2.New("token", &s2.ClientOptions{Endpoints: got}); err != nil {
				t.Fatalf("SDK rejected endpoints: %v", err)
			}
		})
	}
}
