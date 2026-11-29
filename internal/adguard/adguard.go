// Package adguard is a thin REST client for AdGuard Home — just enough for
// wabot to add/remove client-scoped block rules from WhatsApp commands.
//
// AdGuard uses session-cookie auth: POST JSON {name,password} to /control/login,
// grab the Set-Cookie, send it on every subsequent call. The cookie lives for
// session_ttl (30d by default), we re-login on 401.
package adguard

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/cookiejar"
	"strings"
	"sync"
	"time"
)

type Config struct {
	URL      string // e.g. http://127.0.0.1
	User     string
	Password string
}

type Client struct {
	cfg Config
	h   *http.Client

	mu          sync.Mutex
	loggedInAt  time.Time
}

func New(cfg Config) (*Client, error) {
	if cfg.URL == "" || cfg.User == "" || cfg.Password == "" {
		return nil, errors.New("adguard: url/user/password all required")
	}
	cfg.URL = strings.TrimRight(cfg.URL, "/")
	jar, err := cookiejar.New(nil)
	if err != nil {
		return nil, err
	}
	return &Client{
		cfg: cfg,
		h: &http.Client{
			Jar:     jar,
			Timeout: 10 * time.Second,
		},
	}, nil
}

func (c *Client) login(ctx context.Context) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	// Fresh login max once every minute on 401 — AdGuard limits auth attempts.
	if time.Since(c.loggedInAt) < time.Minute && !c.loggedInAt.IsZero() {
		return nil
	}
	body, _ := json.Marshal(map[string]string{"name": c.cfg.User, "password": c.cfg.Password})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.cfg.URL+"/control/login", bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	res, err := c.h.Do(req)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	if res.StatusCode != 200 {
		b, _ := io.ReadAll(io.LimitReader(res.Body, 256))
		return fmt.Errorf("adguard login HTTP %d: %s", res.StatusCode, strings.TrimSpace(string(b)))
	}
	c.loggedInAt = time.Now()
	return nil
}

func (c *Client) do(ctx context.Context, method, path string, in, out any) error {
	call := func() (*http.Response, error) {
		var body io.Reader
		if in != nil {
			b, err := json.Marshal(in)
			if err != nil {
				return nil, err
			}
			body = bytes.NewReader(b)
		}
		req, err := http.NewRequestWithContext(ctx, method, c.cfg.URL+path, body)
		if err != nil {
			return nil, err
		}
		if in != nil {
			req.Header.Set("Content-Type", "application/json")
		}
		return c.h.Do(req)
	}

	res, err := call()
	if err != nil {
		return err
	}
	if res.StatusCode == 401 || res.StatusCode == 403 {
		res.Body.Close()
		if err := c.login(ctx); err != nil {
			return err
		}
		res, err = call()
		if err != nil {
			return err
		}
	}
	defer res.Body.Close()
	if res.StatusCode >= 300 {
		b, _ := io.ReadAll(io.LimitReader(res.Body, 256))
		return fmt.Errorf("adguard %s %s HTTP %d: %s", method, path, res.StatusCode, strings.TrimSpace(string(b)))
	}
	if out != nil {
		return json.NewDecoder(res.Body).Decode(out)
	}
	return nil
}

// --- public surface --------------------------------------------------------

// GetRules returns the current user_rules list.
func (c *Client) GetRules(ctx context.Context) ([]string, error) {
	var r struct {
		UserRules []string `json:"user_rules"`
	}
	if err := c.do(ctx, http.MethodGet, "/control/filtering/status", nil, &r); err != nil {
		return nil, err
	}
	return r.UserRules, nil
}

// SetRules replaces the whole user_rules list.
func (c *Client) SetRules(ctx context.Context, rules []string) error {
	return c.do(ctx, http.MethodPost, "/control/filtering/set_rules",
		map[string][]string{"rules": rules}, nil)
}

// Block adds `||*^$client='<name>'` if it isn't already there. Returns true
// if it actually changed the list. Also catches the IP-based shorthand and
// rewrites it to the name form, so stale rules get normalized.
func (c *Client) Block(ctx context.Context, name string) (bool, error) {
	return c.setMembership(ctx, name, true)
}

// Unblock removes `||*^$client='<name>'`. Returns true if it changed anything.
func (c *Client) Unblock(ctx context.Context, name string) (bool, error) {
	return c.setMembership(ctx, name, false)
}

// Blocked returns the list of client names currently caught by
// `||*^$client='<name>'` catch-all rules.
func (c *Client) Blocked(ctx context.Context) ([]string, error) {
	rules, err := c.GetRules(ctx)
	if err != nil {
		return nil, err
	}
	var names []string
	for _, r := range rules {
		if n := extractCatchAllName(r); n != "" {
			names = append(names, n)
		}
	}
	return names, nil
}

func (c *Client) setMembership(ctx context.Context, name string, want bool) (bool, error) {
	rules, err := c.GetRules(ctx)
	if err != nil {
		return false, err
	}
	target := catchAllRule(name)
	has := false
	kept := rules[:0]
	for _, r := range rules {
		if r == target {
			has = true
			if want {
				kept = append(kept, r)
			}
			continue
		}
		kept = append(kept, r)
	}
	if want && !has {
		kept = append(kept, target)
	}
	if (want && has) || (!want && !has) {
		return false, nil
	}
	return true, c.SetRules(ctx, kept)
}

func catchAllRule(name string) string {
	return "||*^$client='" + name + "'"
}

func extractCatchAllName(rule string) string {
	const prefix = "||*^$client='"
	const suffix = "'"
	if strings.HasPrefix(rule, prefix) && strings.HasSuffix(rule, suffix) {
		return rule[len(prefix) : len(rule)-len(suffix)]
	}
	return ""
}

