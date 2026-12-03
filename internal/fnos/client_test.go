package fnos

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestVerifyTokenChecksBusinessCode(t *testing.T) {
	cases := []struct {
		name    string
		body    string
		wantErr bool
	}{
		{"ok", `{"code":0,"msg":"ok","data":{"username":"admin"}}`, false},
		{"http 200 but business failed", `{"code":1000001,"msg":"token invalid","data":null}`, true},
		{"empty data", `{"code":0,"msg":"ok","data":null}`, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusOK)
				_, _ = w.Write([]byte(tc.body))
			}))
			defer srv.Close()

			c := NewClient(srv.URL, "user", "pass")
			err := c.VerifyToken("token")
			if (err != nil) != tc.wantErr {
				t.Fatalf("VerifyToken() error = %v, wantErr %v", err, tc.wantErr)
			}
		})
	}
}

func TestLoginChecksBusinessCode(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"code":1000001,"message":"bad credentials","token":""}`))
	}))
	defer srv.Close()

	c := NewClient(srv.URL, "user", "pass")
	if _, err := c.Login(); err == nil {
		t.Fatal("Login() should fail when fnOS returns a non-zero business code")
	}
}

func TestLoginReportsHTMLResponse(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`<!doctype html><html><body>fnOS</body></html>`))
	}))
	defer srv.Close()

	c := NewClient(srv.URL, "user", "pass")
	_, err := c.Login()
	if err == nil {
		t.Fatal("Login() should fail when fnOS returns HTML")
	}
	if !strings.Contains(err.Error(), "返回 HTML") {
		t.Fatalf("Login() error = %v, want HTML diagnostic", err)
	}
}
