// Command agentgrid is the developer CLI for the Agentgrid gateway (ADR-062).
//
//	agentgrid login --key gk_test_... [--url http://localhost:8082]
//	agentgrid orders create --amount 20.00 [--id ref] [--note text]
//	agentgrid orders get <id>
//	agentgrid orders list [--status PAID] [--limit 20]
//	agentgrid pay <id> [--as success@sandbox] [--pin 1234]
//	agentgrid trigger order.paid|order.failed|order.processing
//	agentgrid listen --forward http://localhost:3000/webhook
//
// It works with test keys only: nothing it does can move money or touch live orders.
package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"time"

	agentgrid "github.com/ayushks1ngh/agentgrid-sdk/go"
)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	if err := run(ctx, os.Args[1:], os.Stdout, os.Getenv); err != nil {
		fmt.Fprintln(os.Stderr, "agentgrid:", err)
		os.Exit(1)
	}
}

const usage = `usage:
  agentgrid login --key gk_test_... [--url http://localhost:8082]
  agentgrid orders create --amount 20.00 [--id ref] [--note text]
  agentgrid orders get <id>
  agentgrid orders list [--status PAID] [--limit 20]
  agentgrid pay <id> [--as success@sandbox] [--pin 1234]
  agentgrid trigger order.paid|order.failed|order.processing
  agentgrid listen --forward http://localhost:3000/webhook`

// Config is saved by login, readable by its owner only.
type Config struct {
	URL string `json:"url"`
	Key string `json:"key"`
}

func configPath(env func(string) string) string {
	if p := env("AGENTGRID_CONFIG"); p != "" {
		return p
	}
	dir := env("XDG_CONFIG_HOME")
	if dir == "" {
		dir = filepath.Join(env("HOME"), ".config")
	}
	return filepath.Join(dir, "agentgrid", "config.json")
}

func isTestKey(k string) bool {
	return strings.HasPrefix(k, "gk_test_") || strings.HasPrefix(k, "rk_test_")
}

// load reads the saved login; AGENTGRID_KEY and AGENTGRID_URL win over it.
func load(env func(string) string) (Config, error) {
	var c Config
	if b, err := os.ReadFile(configPath(env)); err == nil {
		_ = json.Unmarshal(b, &c)
	}
	if k := env("AGENTGRID_KEY"); k != "" {
		c.Key = k
	}
	if u := env("AGENTGRID_URL"); u != "" {
		c.URL = u
	}
	if c.URL == "" {
		c.URL = "http://localhost:8082"
	}
	if c.Key == "" {
		return c, errors.New("not logged in: run agentgrid login --key gk_test_...")
	}
	if !isTestKey(c.Key) {
		return c, errors.New("the CLI works with test keys only (gk_test_… or rk_test_…)")
	}
	return c, nil
}

func run(ctx context.Context, args []string, out io.Writer, env func(string) string) error {
	if len(args) == 0 {
		return errors.New(usage)
	}
	cmd, rest := args[0], args[1:]
	if cmd == "login" {
		return login(rest, out, env)
	}
	c, err := load(env)
	if err != nil {
		return err
	}
	cl := agentgrid.New(c.URL, c.Key)
	switch cmd {
	case "orders":
		return orders(ctx, cl, rest, out)
	case "pay":
		fs := flag.NewFlagSet("pay", flag.ContinueOnError)
		as := fs.String("as", "success@sandbox", "sandbox payer: success, decline, nofunds, slow or deemed @sandbox")
		pin := fs.String("pin", "1234", "the sandbox PIN (1234 is right)")
		id, err := oneArg(fs, rest, "pay <id>")
		if err != nil {
			return err
		}
		return pay(ctx, cl, id, *as, *pin, out)
	case "trigger":
		if len(rest) != 1 {
			return errors.New("usage: agentgrid trigger order.paid|order.failed|order.processing")
		}
		payer := map[string]string{"order.paid": "success@sandbox", "order.failed": "decline@sandbox", "order.processing": "deemed@sandbox"}[rest[0]]
		if payer == "" {
			return fmt.Errorf("cannot trigger %q: try order.paid, order.failed or order.processing", rest[0])
		}
		o, err := cl.CreateOrder(ctx, agentgrid.OrderInput{OrderID: fmt.Sprintf("cli_%d", time.Now().UnixNano()), Amount: "1.00", Note: "agentgrid trigger " + rest[0]})
		if err != nil {
			return err
		}
		id, _ := o["id"].(string)
		return pay(ctx, cl, id, payer, "1234", out)
	case "listen":
		fs := flag.NewFlagSet("listen", flag.ContinueOnError)
		fwd := fs.String("forward", "", "your local webhook address, like http://localhost:3000/webhook")
		if err := fs.Parse(rest); err != nil {
			return err
		}
		return listen(ctx, c, *fwd, out)
	}
	return fmt.Errorf("unknown command %q\n%s", cmd, usage)
}

func oneArg(fs *flag.FlagSet, args []string, use string) (string, error) {
	// Allow flags before or after the id.
	var pos []string
	for len(args) > 0 {
		if err := fs.Parse(args); err != nil {
			return "", err
		}
		args = fs.Args()
		if len(args) > 0 {
			pos, args = append(pos, args[0]), args[1:]
		}
	}
	if len(pos) != 1 {
		return "", errors.New("usage: agentgrid " + use)
	}
	return pos[0], nil
}

func login(args []string, out io.Writer, env func(string) string) error {
	fs := flag.NewFlagSet("login", flag.ContinueOnError)
	key := fs.String("key", "", "a test key from Developers → Test mode")
	u := fs.String("url", "http://localhost:8082", "the gateway address")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if !isTestKey(*key) {
		return errors.New("login takes a test key (gk_test_… or rk_test_…); the CLI never holds a live key")
	}
	if p, err := url.Parse(*u); err != nil || (p.Scheme != "http" && p.Scheme != "https") || p.Host == "" {
		return fmt.Errorf("--url must be an http(s) address, got %q", *u)
	}
	p := configPath(env)
	if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
		return err
	}
	b, _ := json.MarshalIndent(Config{URL: strings.TrimRight(*u, "/"), Key: *key}, "", "  ")
	if err := os.WriteFile(p, b, 0o600); err != nil {
		return err
	}
	if err := os.Chmod(p, 0o600); err != nil { // WriteFile keeps an existing file's mode
		return err
	}
	fmt.Fprintf(out, "Saved to %s (readable by you only).\n", p)
	return nil
}

func orders(ctx context.Context, cl *agentgrid.Client, args []string, out io.Writer) error {
	if len(args) == 0 {
		return errors.New("usage: agentgrid orders create|get|list")
	}
	var v any
	var err error
	switch args[0] {
	case "create":
		fs := flag.NewFlagSet("orders create", flag.ContinueOnError)
		amount := fs.String("amount", "", "rupees, like 20.00")
		id := fs.String("id", "", "your order id (default: a new one)")
		note := fs.String("note", "", "a note the payer sees")
		if err := fs.Parse(args[1:]); err != nil {
			return err
		}
		if *id == "" {
			*id = fmt.Sprintf("cli_%d", time.Now().UnixNano())
		}
		v, err = cl.CreateOrder(ctx, agentgrid.OrderInput{OrderID: *id, Amount: *amount, Note: *note})
	case "get":
		if len(args) != 2 {
			return errors.New("usage: agentgrid orders get <id>")
		}
		v, err = cl.GetOrder(ctx, args[1])
	case "list":
		fs := flag.NewFlagSet("orders list", flag.ContinueOnError)
		status := fs.String("status", "", "only this status")
		limit := fs.Int("limit", 20, "at most this many")
		if err := fs.Parse(args[1:]); err != nil {
			return err
		}
		v, err = cl.ListOrders(ctx, *status, *limit)
	default:
		return fmt.Errorf("unknown orders command %q", args[0])
	}
	if err != nil {
		return err
	}
	return printJSON(out, v)
}

// pay pays a test order through the hosted checkout's endpoint as a sandbox payer.
func pay(ctx context.Context, cl *agentgrid.Client, id, as, pin string, out io.Writer) error {
	o, err := cl.GetOrder(ctx, id) // with the test key, so only this shop's test orders are found
	if err != nil {
		return err
	}
	if t, _ := o["test"].(bool); !t {
		return errors.New("the CLI pays test orders only")
	}
	b, _ := json.Marshal(map[string]string{"from": as, "pin": pin})
	req, err := http.NewRequestWithContext(ctx, "POST", cl.BaseURL+"/gw/v1/public/orders/"+url.PathEscape(id)+"/pay", bytes.NewReader(b))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := cl.HTTP.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode >= 300 {
		return fmt.Errorf("pay: %s %s", resp.Status, bytes.TrimSpace(raw))
	}
	var v any
	if json.Unmarshal(raw, &v) != nil {
		v = string(raw)
	}
	return printJSON(out, v)
}

// listen reads the gateway's test webhook stream and posts each webhook to forward
// with the same body and headers the gateway would send, so the local server's
// signature check runs unchanged. It reconnects until ctx ends.
func listen(ctx context.Context, c Config, forward string, out io.Writer) error {
	if p, err := url.Parse(forward); err != nil || (p.Scheme != "http" && p.Scheme != "https") || p.Host == "" {
		return errors.New("usage: agentgrid listen --forward http://localhost:3000/webhook")
	}
	hc := &http.Client{Timeout: 10 * time.Second}
	for wait := time.Second; ; {
		err := stream(ctx, c, func(e agentgrid.StreamEvent) {
			status := "failed"
			req, _ := http.NewRequestWithContext(ctx, "POST", forward, strings.NewReader(e.Body))
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("X-Gateway-Event", e.Event)
			req.Header.Set("X-Gateway-Delivery-Id", e.DeliveryID)
			req.Header.Set("X-Gateway-Timestamp", e.Timestamp)
			req.Header.Set("X-Gateway-Signature-V2", e.Signature)
			if resp, err := hc.Do(req); err != nil {
				status = err.Error()
			} else {
				resp.Body.Close()
				status = resp.Status
			}
			fmt.Fprintf(out, "%s  %-20s %s  → %s\n", time.Now().Format("15:04:05"), e.Event, e.DeliveryID, status)
		}, out)
		if ctx.Err() != nil {
			return nil
		}
		var ge *agentgrid.Error
		if errors.As(err, &ge) && ge.Status >= 400 && ge.Status < 500 {
			return err // a refused key will not get better by retrying
		}
		fmt.Fprintf(out, "stream ended (%v); reconnecting in %s\n", err, wait)
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(wait):
		}
		if wait < 30*time.Second {
			wait *= 2
		}
	}
}

func stream(ctx context.Context, c Config, each func(agentgrid.StreamEvent), out io.Writer) error {
	req, err := http.NewRequestWithContext(ctx, "GET", strings.TrimRight(c.URL, "/")+"/gw/v1/webhooks/stream", nil)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+c.Key)
	req.Header.Set("Accept", "text/event-stream")
	resp, err := http.DefaultClient.Do(req) // no timeout: the stream stays open
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		var j map[string]any
		_ = json.NewDecoder(io.LimitReader(resp.Body, 1<<16)).Decode(&j)
		msg, _ := j["error"].(string)
		if msg == "" {
			msg = resp.Status
		}
		return &agentgrid.Error{Message: msg, Status: resp.StatusCode}
	}
	fmt.Fprintf(out, "Listening for test webhooks from %s (Ctrl-C to stop)\n", c.URL)
	sc := bufio.NewScanner(resp.Body)
	sc.Buffer(make([]byte, 64<<10), 4<<20)
	for sc.Scan() {
		d, ok := strings.CutPrefix(sc.Text(), "data: ")
		if !ok {
			continue
		}
		var e agentgrid.StreamEvent
		if json.Unmarshal([]byte(d), &e) == nil && e.Body != "" {
			each(e)
		}
	}
	if err := sc.Err(); err != nil {
		return err
	}
	return io.EOF
}

func printJSON(out io.Writer, v any) error {
	b, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	_, err = fmt.Fprintln(out, string(b))
	return err
}
