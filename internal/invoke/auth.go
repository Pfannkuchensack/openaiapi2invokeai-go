package invoke

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"
)

// ErrCredentialsRequired is returned when InvokeAI runs in multiuser mode
// (the default since InvokeAI 7) and the proxy has no login configured.
var ErrCredentialsRequired = errors.New(
	"InvokeAI runs in multiuser mode and requires a login: set --invoke-email and --invoke-password " +
		"(or INVOKE_EMAIL / INVOKE_PASSWORD, or invoke_email / invoke_password in config.toml)")

// tokenRenewMargin is how long before its expiry a token is replaced by a fresh login.
const tokenRenewMargin = 10 * time.Minute

// auth holds the InvokeAI session of the proxy.
//
// InvokeAI 7 enables multiuser mode by default: every API route and the
// Socket.IO handshake then require a JWT, obtained by logging in with email and
// password. Single-user installations (and InvokeAI 6 without multiuser) need
// no token at all; the mode is detected through GET /api/v1/auth/status.
type auth struct {
	email    string
	password string

	mu        sync.Mutex
	known     bool // mode detected
	multiuser bool
	token     string
	expiresAt time.Time
	user      string
	isAdmin   bool
}

// AuthStatus describes the proxy's session with InvokeAI, for the admin UI.
type AuthStatus struct {
	Known          bool   // whether the mode could be detected
	Multiuser      bool   // InvokeAI requires a login
	HasCredentials bool   // email and password are configured
	LoggedIn       bool   // a valid token is held
	User           string // email of the logged-in account
	IsAdmin        bool
	ExpiresAt      time.Time
	Error          string
}

// AuthStatus reports the current session, logging in first if needed.
func (c *Client) AuthStatus(ctx context.Context) AuthStatus {
	_, err := c.authToken(ctx)

	c.auth.mu.Lock()
	defer c.auth.mu.Unlock()
	st := AuthStatus{
		Known:          c.auth.known,
		Multiuser:      c.auth.multiuser,
		HasCredentials: c.auth.email != "",
		LoggedIn:       c.auth.token != "",
		User:           c.auth.user,
		IsAdmin:        c.auth.isAdmin,
		ExpiresAt:      c.auth.expiresAt,
	}
	if err != nil {
		st.Error = err.Error()
	}
	return st
}

// authToken returns the bearer token to send, or "" when InvokeAI needs none.
func (c *Client) authToken(ctx context.Context) (string, error) {
	a := &c.auth
	a.mu.Lock()
	defer a.mu.Unlock()

	if a.token != "" && time.Until(a.expiresAt) > tokenRenewMargin {
		return a.token, nil
	}

	if !a.known {
		multiuser, err := c.detectMultiuser(ctx)
		if err != nil {
			return "", err
		}
		a.known = true
		a.multiuser = multiuser
		if multiuser {
			c.log.Info("InvokeAI runs in multiuser mode")
		} else {
			c.log.Info("InvokeAI runs in single-user mode, no login needed")
		}
	}

	if !a.multiuser {
		return "", nil
	}
	if a.email == "" || a.password == "" {
		return "", ErrCredentialsRequired
	}

	if err := c.login(ctx); err != nil {
		return "", err
	}
	return a.token, nil
}

// detectMultiuser asks InvokeAI whether it requires a login. The status route
// is open in every mode; InvokeAI versions without it predate multiuser support.
func (c *Client) detectMultiuser(ctx context.Context) (bool, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.baseURL+"/api/v1/auth/status", nil)
	if err != nil {
		return false, err
	}
	resp, err := c.httpClient.Do(req)
	if err != nil {
		return false, fmt.Errorf("auth status: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode == http.StatusNotFound {
		return false, nil
	}
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		return false, fmt.Errorf("auth status failed (status %d): %s", resp.StatusCode, string(body))
	}

	var st struct {
		MultiuserEnabled bool `json:"multiuser_enabled"`
		SetupRequired    bool `json:"setup_required"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&st); err != nil {
		return false, fmt.Errorf("decode auth status: %w", err)
	}
	if st.MultiuserEnabled && st.SetupRequired {
		return true, errors.New("InvokeAI has no administrator yet: open the InvokeAI web UI once and create the admin account")
	}
	return st.MultiuserEnabled, nil
}

// login exchanges the configured credentials for a token. Caller holds a.mu.
func (c *Client) login(ctx context.Context) error {
	a := &c.auth
	body, _ := json.Marshal(map[string]any{
		"email":       a.email,
		"password":    a.password,
		"remember_me": true, // 7-day token instead of 1 day; renewed on use anyway
	})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.baseURL+"/api/v1/auth/login", bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return fmt.Errorf("login: %w", err)
	}
	defer resp.Body.Close()

	switch resp.StatusCode {
	case http.StatusOK:
	case http.StatusUnauthorized:
		return fmt.Errorf("InvokeAI login as %s failed: wrong email or password", a.email)
	case http.StatusForbidden:
		msg, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		// Either the account is disabled, or multiuser got switched off meanwhile.
		a.known = false
		return fmt.Errorf("InvokeAI login as %s refused: %s", a.email, strings.TrimSpace(string(msg)))
	default:
		msg, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		return fmt.Errorf("InvokeAI login failed (status %d): %s", resp.StatusCode, string(msg))
	}

	var lr struct {
		Token     string `json:"token"`
		ExpiresIn int    `json:"expires_in"`
		User      struct {
			Email   string `json:"email"`
			IsAdmin bool   `json:"is_admin"`
		} `json:"user"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&lr); err != nil {
		return fmt.Errorf("decode login response: %w", err)
	}
	if lr.Token == "" {
		return errors.New("InvokeAI login returned no token")
	}

	a.token = lr.Token
	a.expiresAt = tokenExpiry(lr.Token, time.Duration(lr.ExpiresIn)*time.Second)
	a.user = lr.User.Email
	a.isAdmin = lr.User.IsAdmin
	c.log.Info("logged in to InvokeAI", "user", a.user, "admin", a.isAdmin, "expires", a.expiresAt.Format(time.RFC3339))
	return nil
}

// adoptRefreshedToken stores the token InvokeAI hands back in X-Refreshed-Token
// (sliding session expiry), unless the token in use has changed meanwhile.
func (c *Client) adoptRefreshedToken(used, refreshed string) {
	if used == "" || refreshed == "" {
		return
	}
	a := &c.auth
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.token != used {
		return
	}
	a.token = refreshed
	a.expiresAt = tokenExpiry(refreshed, 0)
}

// invalidateToken drops a token InvokeAI rejected, so the next request detects
// the mode again and logs in anew.
func (c *Client) invalidateToken(used string) {
	a := &c.auth
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.token == used {
		a.token = ""
		a.expiresAt = time.Time{}
		a.known = false
	}
}

// tokenExpiry reads the exp claim of a JWT. The signature is not checked: the
// proxy only uses it to know when to log in again.
func tokenExpiry(token string, fallback time.Duration) time.Time {
	if fallback <= 0 {
		fallback = 24 * time.Hour
	}
	parts := strings.Split(token, ".")
	if len(parts) == 3 {
		if payload, err := base64.RawURLEncoding.DecodeString(parts[1]); err == nil {
			var claims struct {
				Exp float64 `json:"exp"`
			}
			if json.Unmarshal(payload, &claims) == nil && claims.Exp > 0 {
				return time.Unix(int64(claims.Exp), 0)
			}
		}
	}
	return time.Now().Add(fallback)
}

// do sends a request to InvokeAI with the session token. A request InvokeAI
// rejects with 401 is retried once after logging in again.
func (c *Client) do(ctx context.Context, method, path string, body []byte, contentType string) (*http.Response, error) {
	for attempt := 0; ; attempt++ {
		token, err := c.authToken(ctx)
		if err != nil {
			return nil, err
		}

		var rdr io.Reader
		if body != nil {
			rdr = bytes.NewReader(body)
		}
		req, err := http.NewRequestWithContext(ctx, method, c.baseURL+path, rdr)
		if err != nil {
			return nil, err
		}
		if contentType != "" {
			req.Header.Set("Content-Type", contentType)
		}
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}

		resp, err := c.httpClient.Do(req)
		if err != nil {
			return nil, err
		}
		c.adoptRefreshedToken(token, resp.Header.Get("X-Refreshed-Token"))

		if resp.StatusCode == http.StatusUnauthorized && attempt == 0 {
			io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
			resp.Body.Close()
			c.log.Info("InvokeAI rejected the session, logging in again", "path", path)
			c.invalidateToken(token)
			continue
		}
		return resp, nil
	}
}
