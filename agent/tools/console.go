package tools

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// ErrNotFound is returned by a Console when the thing does not exist.
var ErrNotFound = errors.New("tools: not found")

// Console is the only way the tools reach the system: GET requests to the back
// office's admin API. It is an interface so tests need no server.
type Console interface {
	Get(ctx context.Context, path string, query url.Values, out any) error
}

// HTTPConsole is a Console over HTTP with the admin token. It only ever sends
// GET, so a tool cannot change anything through it.
type HTTPConsole struct {
	BaseURL string
	Token   string
	Client  *http.Client
}

func (c HTTPConsole) Get(ctx context.Context, path string, q url.Values, out any) error {
	u := strings.TrimRight(c.BaseURL, "/") + path
	if len(q) > 0 {
		u += "?" + q.Encode()
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+c.Token)
	cl := c.Client
	if cl == nil {
		cl = &http.Client{Timeout: 10 * time.Second}
	}
	resp, err := cl.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	switch {
	case resp.StatusCode == http.StatusNotFound:
		return ErrNotFound
	case resp.StatusCode != http.StatusOK:
		return fmt.Errorf("console %s: %d", path, resp.StatusCode)
	}
	return json.Unmarshal(body, out)
}
