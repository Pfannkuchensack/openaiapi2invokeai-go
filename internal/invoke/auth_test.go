package invoke

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

// fakeJWT builds an unsigned token whose exp claim lies d from now.
func fakeJWT(id string, d time.Duration) string {
	enc := base64.RawURLEncoding
	payload, _ := json.Marshal(map[string]any{"sub": id, "exp": time.Now().Add(d).Unix()})
	return enc.EncodeToString([]byte(`{"alg":"HS256"}`)) + "." + enc.EncodeToString(payload) + ".sig"
}

type fakeInvoke struct {
	mu        sync.Mutex
	multiuser bool
	noStatus  bool // InvokeAI without the auth routes
	valid     map[string]bool
	logins    int
	refreshTo string // handed out as X-Refreshed-Token on POST
	seenAuth  []string
}

func (f *fakeInvoke) handler(t *testing.T) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/v1/auth/status", func(w http.ResponseWriter, r *http.Request) {
		if f.noStatus {
			http.NotFound(w, r)
			return
		}
		json.NewEncoder(w).Encode(map[string]any{"multiuser_enabled": f.multiuser, "setup_required": false})
	})
	mux.HandleFunc("POST /api/v1/auth/login", func(w http.ResponseWriter, r *http.Request) {
		var req struct{ Email, Password string }
		json.NewDecoder(r.Body).Decode(&req)
		if req.Email != "proxy@example.com" || req.Password != "secret" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		f.mu.Lock()
		f.logins++
		tok := fakeJWT(fmt.Sprintf("login%d", f.logins), 7*24*time.Hour)
		f.valid[tok] = true
		f.mu.Unlock()
		json.NewEncoder(w).Encode(map[string]any{
			"token": tok, "expires_in": 604800,
			"user": map[string]any{"email": req.Email, "is_admin": false},
		})
	})
	mux.HandleFunc("/api/v1/queue/default/status", func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		authz := r.Header.Get("Authorization")
		f.seenAuth = append(f.seenAuth, authz)
		ok := !f.multiuser || f.valid[strings.TrimPrefix(authz, "Bearer ")]
		refresh := f.refreshTo
		f.mu.Unlock()
		if !ok {
			w.WriteHeader(http.StatusUnauthorized)
			io.WriteString(w, `{"detail":"Authentication required"}`)
			return
		}
		if r.Method == http.MethodPost && refresh != "" {
			f.mu.Lock()
			f.valid[refresh] = true
			f.mu.Unlock()
			w.Header().Set("X-Refreshed-Token", refresh)
		}
		io.WriteString(w, `{"queue":{"pending":1,"in_progress":0,"completed":2,"failed":0}}`)
	})
	return mux
}

func newFake(t *testing.T, f *fakeInvoke, opts ...Option) (*Client, *httptest.Server) {
	t.Helper()
	if f.valid == nil {
		f.valid = map[string]bool{}
	}
	srv := httptest.NewServer(f.handler(t))
	t.Cleanup(srv.Close)
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	return NewClient(srv.URL+"/", 5*time.Second, log, opts...), srv
}

func TestMultiuserLogsInAndSendsBearer(t *testing.T) {
	f := &fakeInvoke{multiuser: true}
	c, _ := newFake(t, f, WithCredentials("proxy@example.com", "secret"))

	qs, err := c.QueueStatus(context.Background())
	if err != nil {
		t.Fatalf("QueueStatus: %v", err)
	}
	if qs.Completed != 2 {
		t.Fatalf("completed = %d", qs.Completed)
	}
	if _, err := c.QueueStatus(context.Background()); err != nil {
		t.Fatal(err)
	}
	if f.logins != 1 {
		t.Fatalf("logins = %d, want 1 (token reused)", f.logins)
	}
	for _, a := range f.seenAuth {
		if !strings.HasPrefix(a, "Bearer ") {
			t.Fatalf("request without bearer token: %q", a)
		}
	}
	st := c.AuthStatus(context.Background())
	if !st.Multiuser || !st.LoggedIn || st.User != "proxy@example.com" || st.Error != "" {
		t.Fatalf("unexpected auth status: %+v", st)
	}
}

func TestMultiuserWithoutCredentials(t *testing.T) {
	f := &fakeInvoke{multiuser: true}
	c, _ := newFake(t, f)

	_, err := c.QueueStatus(context.Background())
	if !errors.Is(err, ErrCredentialsRequired) {
		t.Fatalf("err = %v, want ErrCredentialsRequired", err)
	}
}

func TestWrongPassword(t *testing.T) {
	f := &fakeInvoke{multiuser: true}
	c, _ := newFake(t, f, WithCredentials("proxy@example.com", "nope"))

	_, err := c.QueueStatus(context.Background())
	if err == nil || !strings.Contains(err.Error(), "wrong email or password") {
		t.Fatalf("err = %v", err)
	}
}

func TestRejectedTokenTriggersNewLogin(t *testing.T) {
	f := &fakeInvoke{multiuser: true}
	c, _ := newFake(t, f, WithCredentials("proxy@example.com", "secret"))

	if _, err := c.QueueStatus(context.Background()); err != nil {
		t.Fatal(err)
	}
	// Server restart with a new secret, password change, ...: all tokens die.
	f.mu.Lock()
	f.valid = map[string]bool{}
	f.mu.Unlock()

	if _, err := c.QueueStatus(context.Background()); err != nil {
		t.Fatalf("after revocation: %v", err)
	}
	if f.logins != 2 {
		t.Fatalf("logins = %d, want 2", f.logins)
	}
}

func TestRefreshedTokenIsAdopted(t *testing.T) {
	f := &fakeInvoke{multiuser: true, refreshTo: fakeJWT("refreshed", 7*24*time.Hour)}
	c, _ := newFake(t, f, WithCredentials("proxy@example.com", "secret"))

	resp, err := c.do(context.Background(), http.MethodPost, "/api/v1/queue/default/status", []byte("{}"), "application/json")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()

	tok, err := c.authToken(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if tok != f.refreshTo {
		t.Fatalf("token not replaced by X-Refreshed-Token")
	}
}

func TestSingleUserAndOldInvokeSendNoToken(t *testing.T) {
	for name, f := range map[string]*fakeInvoke{
		"single-user": {multiuser: false},
		"pre-auth":    {noStatus: true},
	} {
		t.Run(name, func(t *testing.T) {
			c, _ := newFake(t, f, WithCredentials("proxy@example.com", "secret"))
			if _, err := c.QueueStatus(context.Background()); err != nil {
				t.Fatal(err)
			}
			if f.logins != 0 || f.seenAuth[0] != "" {
				t.Fatalf("logged in (%d) or sent auth %q without need", f.logins, f.seenAuth[0])
			}
		})
	}
}

func TestTokenExpiryFromJWT(t *testing.T) {
	exp := tokenExpiry(fakeJWT("x", 2*time.Hour), 0)
	if d := time.Until(exp); d < 119*time.Minute || d > 121*time.Minute {
		t.Fatalf("expiry in %v, want ~2h", d)
	}
	if d := time.Until(tokenExpiry("not-a-jwt", time.Hour)); d < 59*time.Minute || d > 61*time.Minute {
		t.Fatalf("fallback expiry in %v, want ~1h", d)
	}
}

func TestSocketURLKeepsSubPath(t *testing.T) {
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	c := NewClient("https://example.com/invoke/", time.Second, log)
	u, err := c.socketIOURL()
	if err != nil {
		t.Fatal(err)
	}
	if want := "wss://example.com/invoke/ws/socket.io/?EIO=4&transport=websocket"; u != want {
		t.Fatalf("socket url = %s, want %s", u, want)
	}
}
