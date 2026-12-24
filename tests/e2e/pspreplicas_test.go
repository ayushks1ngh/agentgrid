package e2e

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

// Two copies of the PSP as real processes on one database (ADR-109), and what happens to payments
// while the leading one is killed, frozen or replaced. Needs Postgres: `make test-pg`.

type pspProc struct {
	cmd  *exec.Cmd
	url  string
	log  *lockedBuf
	gone chan struct{}
}

type lockedBuf struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *lockedBuf) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}
func (l *lockedBuf) String() string { l.mu.Lock(); defer l.mu.Unlock(); return l.b.String() }

func (p *pspProc) leads() bool { return strings.Contains(p.log.String(), `"msg":"leading"`) }

func waitUntil(t *testing.T, what string, f func() bool) time.Duration {
	t.Helper()
	from := time.Now()
	for time.Since(from) < 20*time.Second {
		if f() {
			return time.Since(from)
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("never: %s", what)
	return 0
}

func TestReplicasOfThePSPLoseNothingWhenTheLeaderGoes(t *testing.T) {
	db := os.Getenv("OPENUPI_TEST_PG")
	if db == "" {
		t.Skip("OPENUPI_TEST_PG is not set")
	}
	ctx := context.Background()
	pool, err := pgxpool.New(ctx, db)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	// The PSP's own tables only; they are made by the first copy if they are not there.
	pool.Exec(ctx, `DROP TABLE IF EXISTS gw_order, gw_doc, psp_lease, psp_epoch`)

	dir := t.TempDir()
	bin := filepath.Join(dir, "pspd")
	if out, err := exec.Command("go", "build", "-o", bin, "github.com/ayushks1ngh/npci/psp/cmd/pspd").CombinedOutput(); err != nil {
		t.Fatalf("build: %v %s", err, out)
	}
	const apiKey = "k_failover"
	sum := sha256.Sum256([]byte(apiKey))
	shops, _ := json.Marshal([]map[string]string{{"id": "shop-1", "name": "Bob Stores", "vpa": "bob@beta", "keySha256": hex.EncodeToString(sum[:])}})
	file := filepath.Join(dir, "shops.json")
	if err := os.WriteFile(file, shops, 0o600); err != nil {
		t.Fatal(err)
	}
	ln, err := net.Listen("tcp", "127.0.0.2:0")
	if err != nil {
		t.Skipf("no second loopback address here: %v", err)
	}
	_, port, _ := net.SplitHostPort(ln.Addr().String())
	ln.Close()
	swURL, w := liteNetURL(t, time.Second)

	start := func(ip string) *pspProc {
		p := &pspProc{cmd: exec.Command(bin), url: "http://" + ip + ":" + port, log: &lockedBuf{}, gone: make(chan struct{})}
		p.cmd.Env = append(os.Environ(), "PSP_ID=psp-alpha", "PSP_ADDR="+ip+":"+port, "SWITCH_URL="+swURL, fmt.Sprintf("SWITCH_CELL=%d", cell),
			"MERCHANTS_FILE="+file, "GATEWAY_POSTGRES_URL="+db, "GATEWAY_PUBLIC_URL=http://localhost:9000", "PSP_HA=true", "PSP_HA_HOST="+ip, "PSP_HA_TTL=2s",
			"AUTH_KEY="+strings.Repeat("ab", 32), "AGENT_RECORD_KEY="+strings.Repeat("A", 43))
		p.cmd.Stdout, p.cmd.Stderr = p.log, p.log
		if err := p.cmd.Start(); err != nil {
			t.Fatal(err)
		}
		go func() { p.cmd.Wait(); close(p.gone) }()
		t.Cleanup(func() {
			p.cmd.Process.Signal(syscall.SIGCONT)
			p.cmd.Process.Kill()
			<-p.gone
			if t.Failed() {
				t.Logf("%s:\n%s", p.url, p.log)
			}
		})
		return p
	}
	client := &http.Client{Timeout: 20 * time.Second}
	call := func(p *pspProc, method, path, body string) (int, map[string]any, error) {
		req, _ := http.NewRequest(method, p.url+path, strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+apiKey)
		resp, err := client.Do(req)
		if err != nil {
			return 0, nil, err
		}
		defer resp.Body.Close()
		raw, _ := io.ReadAll(resp.Body)
		var out map[string]any
		_ = json.Unmarshal(raw, &out)
		return resp.StatusCode, out, nil
	}
	// buy makes one order and pays it through p, as a shop and a customer who try again would.
	var errs atomic.Int32
	buy := func(p *pspProc, ref string) error {
		var id string
		for try := 0; try < 60; try++ {
			if try > 0 {
				errs.Add(1)
				time.Sleep(100 * time.Millisecond)
			}
			if id == "" {
				code, out, err := call(p, "POST", "/gw/v1/orders", `{"orderId":"`+ref+`","amount":"1.00"}`)
				if err != nil || code != 200 {
					continue
				}
				id, _ = out["id"].(string)
			}
			call(p, "POST", "/gw/v1/public/orders/"+id+"/pay", `{"from":"alice@alpha","pin":"`+pin+`"}`)
			if code, out, err := call(p, "GET", "/gw/v1/orders/"+id, ""); err == nil && code == 200 && out["status"] == "PAID" {
				return nil
			}
		}
		return fmt.Errorf("%s was never paid", ref)
	}
	_, _, bobBefore := w.balances()
	bought, waiting := 0, 0
	// during runs customers through p while something happens to the leader.
	during := func(p *pspProc, name string, happens func()) (took time.Duration, retries int32) {
		t.Helper()
		errs.Store(0)
		const buyers, each = 6, 25
		var wg sync.WaitGroup
		half := make(chan struct{})
		var once sync.Once
		var n, unpaid atomic.Int32
		from := time.Now()
		for b := range buyers {
			wg.Add(1)
			go func() {
				defer wg.Done()
				for i := range each {
					if err := buy(p, fmt.Sprintf("%s-%d-%d", name, b, i)); err != nil {
						if name != "killed" {
							t.Error(err)
						}
						unpaid.Add(1)
					}
					if n.Add(1) == buyers*each/3 {
						once.Do(func() { close(half) })
					}
				}
			}()
		}
		<-half
		happens()
		wg.Wait()
		// A leader killed between storing a payment and the switch receiving it leaves an order that is
		// "being confirmed" until the grace has passed (TestAPaymentThatNeverReachedTheSwitch...). Each
		// buyer has one call open at a time, so that is the most there can be.
		if n := int(unpaid.Load()); n > buyers {
			t.Fatalf("%s: %d orders were not paid", name, n)
		}
		waiting += int(unpaid.Load())
		bought += buyers*each - int(unpaid.Load())
		if _, _, bob := w.balances(); bob-bobBefore != int64(bought)*100 {
			t.Fatalf("%s: %d orders of ₹1 were paid, and Bob got %d paise", name, bought, bob-bobBefore)
		}
		return time.Since(from), errs.Load()
	}

	a := start("127.0.0.1")
	waitUntil(t, "the first copy leads", a.leads)
	b := start("127.0.0.2")
	waitUntil(t, "the standby answers", func() bool { c, _, err := call(b, "GET", "/gw/v1/orders/none", ""); return err == nil && c == 404 })
	if b.leads() {
		t.Fatal("two leaders")
	}

	// 1. The leader is killed without warning.
	var died time.Time
	during(b, "killed", func() { died = time.Now(); a.cmd.Process.Kill(); <-a.gone })
	if !b.leads() {
		t.Fatal("the standby did not take over")
	}
	t.Logf("killed: everything answered %v after the kill", time.Since(died).Round(10*time.Millisecond))

	// 2. A new version takes the old one's place: a clean stop, and no request may fail.
	c := start("127.0.0.1")
	waitUntil(t, "the new copy answers", func() bool {
		code, _, err := call(c, "GET", "/gw/v1/orders/none", "")
		return err == nil && code == 404
	})
	if _, retries := during(c, "replaced", func() { b.cmd.Process.Signal(syscall.SIGTERM); <-b.gone }); retries != 0 {
		t.Errorf("a planned change made %d requests fail", retries)
	}
	if !c.leads() {
		t.Fatal("the new copy does not lead")
	}

	// 3. The leader freezes, another takes over, and the frozen one wakes up believing it still leads.
	d := start("127.0.0.2")
	waitUntil(t, "the last copy answers", func() bool {
		code, _, err := call(d, "GET", "/gw/v1/orders/none", "")
		return err == nil && code == 404
	})
	c.cmd.Process.Signal(syscall.SIGSTOP)
	waitUntil(t, "a frozen leader is replaced", d.leads)
	c.cmd.Process.Signal(syscall.SIGCONT)
	select {
	case <-c.gone:
	case <-time.After(10 * time.Second):
		t.Fatal("a replaced leader kept running")
	}
	during(d, "after", func() {})

	// Every order any copy confirmed is there and paid, once.
	var orders, paid, attempts, held int
	if err := pool.QueryRow(ctx, `SELECT count(*), count(*) FILTER (WHERE doc->>'status' = 'PAID'),
		count(*) FILTER (WHERE (SELECT count(*) FROM jsonb_array_elements(doc->'attempts') x WHERE x->>'state' = 'SUCCESS') = 1),
		count(*) FILTER (WHERE doc->>'status' = 'PROCESSING') FROM gw_order`).Scan(&orders, &paid, &attempts, &held); err != nil {
		t.Fatal(err)
	}
	if orders != bought+waiting || paid != bought || attempts != bought || held != waiting {
		t.Fatalf("stored: %d orders, %d paid, %d with one successful payment; want %d paid; %d of %d held", orders, paid, attempts, bought, held, waiting)
	}
}
