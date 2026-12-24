// Command loadgen drives push payments at a switch and reports throughput and
// latency, then checks the back office agrees with what it sent. It is how the
// published load figures are produced; see docs/LOAD.md.
//
//	loadgen -gen 200 > /tmp/load.env          # accounts for the load compose override
//	loadgen -rates 200,400,600 -duration 20s   # open loop: fixed arrival rates (payments per second)
//	loadgen -switch http://localhost:18090 -accounts 200 -steps 8,16,32 -duration 20s \
//	        -console http://localhost:18091 -token dev-admin-token
package main

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"flag"
	"fmt"
	"log/slog"
	"math/big"
	"net/http"
	"os"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"connectrpc.com/connect"
	"github.com/ayushks1ngh/npci/api/connectsign"
	openupiv1 "github.com/ayushks1ngh/npci/api/gen/openupi/v1"
	"github.com/ayushks1ngh/npci/api/gen/openupi/v1/openupiv1connect"
	"github.com/ayushks1ngh/npci/core/txnid"
)

// participant is the sender id in every message: "loadgen", or the signing identity.
var participant = "loadgen"

func main() {
	gen := flag.Int("gen", 0, "print an env file with this many payers and payees, then exit")
	sw := flag.String("switch", "http://localhost:18090", "switch base URL")
	cell := flag.Uint("cell", 1, "cell the switch serves")
	accounts := flag.Int("accounts", 200, "payers and payees to spread load over (must match -gen)")
	steps := flag.String("steps", "8,16,32", "concurrency levels, one run each")
	dur := flag.Duration("duration", 15*time.Second, "length of each run")
	minor := flag.Int64("amount", 100, "amount of each payment, minor units")
	timeout := flag.Duration("timeout", 10*time.Second, "per-request timeout")
	console := flag.String("console", "", "back office URL, to verify counts afterwards")
	token := flag.String("token", "dev-admin-token", "back office admin token")
	rates := flag.String("rates", "", "open loop: arrival rates (payments per second), one run each, instead of -steps")
	inflight := flag.Int64("inflight", 5000, "open loop: most requests outstanding; arrivals beyond it are shed and counted")
	p50Limit := flag.Duration("p50", 250*time.Millisecond, "open loop: the median wait a rate may have and still count as kept up")
	tolerant := flag.Bool("tolerant", false, "verify for a run with injected failures: some payments end unknown before they resolve")
	wait := flag.Duration("wait", 120*time.Second, "longest to wait for the back office to catch up before failing")
	flag.Parse()

	if *gen > 0 {
		generate(*gen)
		return
	}
	// With SIGN_* set the generator is a signing PSP (its participant must be in the key ring).
	signing, err := connectsign.FromEnv(context.Background(), slog.New(slog.NewTextHandler(os.Stderr, nil)), "")
	if err != nil {
		fmt.Fprintln(os.Stderr, "error:", err)
		os.Exit(2)
	}
	participant = signing.ID("loadgen")
	base := &http.Transport{MaxIdleConns: 1024, MaxIdleConnsPerHost: 1024, IdleConnTimeout: 90 * time.Second}
	defer signing.Close()
	hc := &http.Client{Transport: signing.RoundTripper(base, "", "switch")}
	client := openupiv1connect.NewSwitchServiceClient(hc, *sw)

	if *rates != "" {
		openLoop(client, txnid.Cell(*cell), *rates, *accounts, *minor, *dur, *timeout, *inflight, *p50Limit, *console, *token, *wait, *tolerant)
		return
	}
	var totalOK int64
	fmt.Printf("%-6s %8s %8s %8s %8s %8s %9s %8s %8s %8s %8s\n", "conc", "paid", "declined", "failed", "deemed", "errors", "tps", "p50", "p95", "p99", "max")
	for _, s := range strings.Split(*steps, ",") {
		c, err := strconv.Atoi(strings.TrimSpace(s))
		if err != nil || c <= 0 {
			fmt.Fprintln(os.Stderr, "bad -steps:", s)
			os.Exit(2)
		}
		r := run(client, txnid.Cell(*cell), c, *accounts, *minor, *dur, *timeout)
		totalOK += r.paid
		fmt.Println(r.line(c))
	}
	if *console != "" {
		if err := verify(*console, *token, totalOK, *wait); err != nil {
			fmt.Println("VERIFY FAILED:", err)
			os.Exit(1)
		}
	}
}

func generate(n int) {
	var vpas, a, b []string
	for i := 1; i <= n; i++ {
		vpas = append(vpas, fmt.Sprintf("u%04d@alpha=bank-a:a%04d:U%d", i, i, i), fmt.Sprintf("v%04d@beta=bank-b:b%04d:V%d", i, i, i))
		a = append(a, fmt.Sprintf("a%04d:U%d:1000000000", i, i))
		b = append(b, fmt.Sprintf("b%04d:V%d:0", i, i))
	}
	fmt.Printf("LOAD_VPAS=%s\nLOAD_BANK_A=%s\nLOAD_BANK_B=%s\n", strings.Join(vpas, ","), strings.Join(a, ","), strings.Join(b, ","))
}

type result struct {
	paid, declined, failed, deemed, errs int64
	lat                                  []time.Duration
	took                                 time.Duration
}

func (r result) line(c int) string {
	sort.Slice(r.lat, func(i, j int) bool { return r.lat[i] < r.lat[j] })
	pct := func(p float64) time.Duration {
		if len(r.lat) == 0 {
			return 0
		}
		return r.lat[int(float64(len(r.lat)-1)*p)]
	}
	n := r.paid + r.declined + r.failed + r.deemed
	return fmt.Sprintf("%-6d %8d %8d %8d %8d %8d %9.1f %8s %8s %8s %8s", c, r.paid, r.declined, r.failed, r.deemed, r.errs,
		float64(n)/r.took.Seconds(), ms(pct(0.50)), ms(pct(0.95)), ms(pct(0.99)), ms(pct(1)))
}

func ms(d time.Duration) string { return fmt.Sprintf("%.1fms", float64(d.Microseconds())/1000) }

func run(client openupiv1connect.SwitchServiceClient, cell txnid.Cell, conc, accounts int, minor int64, dur, timeout time.Duration) result {
	var (
		res  result
		mu   sync.Mutex
		stop atomic.Bool
		wg   sync.WaitGroup
	)
	start := time.Now()
	time.AfterFunc(dur, func() { stop.Store(true) })
	for w := 0; w < conc; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			var lat []time.Duration
			var paid, declined, failed, deemed, errs int64
			for !stop.Load() {
				id, err := txnid.New(cell, time.Now(), rand.Reader)
				if err != nil {
					errs++
					continue
				}
				i, _ := rand.Int(rand.Reader, big.NewInt(int64(accounts)))
				j, _ := rand.Int(rand.Reader, big.NewInt(int64(accounts)))
				ctx, cancel := context.WithTimeout(context.Background(), timeout)
				t0 := time.Now()
				resp, err := client.Pay(ctx, connect.NewRequest(&openupiv1.PayRequest{
					Header:            &openupiv1.Header{ApiVersion: "v1", TxnId: id.String(), MsgId: "m1", ParticipantId: participant},
					PayerVpa:          fmt.Sprintf("u%04d@alpha", i.Int64()+1),
					PayeeVpa:          fmt.Sprintf("v%04d@beta", j.Int64()+1),
					Amount:            &openupiv1.Amount{MinorUnits: minor, Currency: "INR"},
					EncryptedPinBlock: []byte("1234"),
				}))
				cancel()
				lat = append(lat, time.Since(t0))
				switch {
				case err != nil:
					errs++
				case resp.Msg.State == openupiv1.TxnState_TXN_STATE_SUCCESS:
					paid++
				case resp.Msg.State == openupiv1.TxnState_TXN_STATE_DECLINED:
					declined++
				case resp.Msg.State == openupiv1.TxnState_TXN_STATE_DEEMED:
					deemed++
				default:
					failed++
				}
			}
			mu.Lock()
			res.paid += paid
			res.declined += declined
			res.failed += failed
			res.deemed += deemed
			res.errs += errs
			res.lat = append(res.lat, lat...)
			mu.Unlock()
		}()
	}
	wg.Wait()
	res.took = time.Since(start)
	return res
}

// verify waits for the back office to catch up with the switch's events, then
// checks it saw exactly the payments loadgen was told succeeded and that
// nothing is left unfinished. The wait is itself a measurement: it is how far
// behind the back office ran.
func verify(console, token string, wantPaid int64, wait time.Duration) error {
	unfinished := []string{"TXN_STATE_DEEMED", "TXN_STATE_INITIATED", "TXN_STATE_VALIDATED", "TXN_STATE_DEBIT_HELD", "TXN_STATE_CREDIT_SENT", "TXN_STATE_CAPTURED", "TXN_STATE_REVERSAL_PENDING", "TXN_STATE_REVERSING"}
	start := time.Now()
	var last map[string]int64
	for {
		o, err := overview(console, token)
		if err != nil {
			return err
		}
		last = o
		done := o["TXN_STATE_SUCCESS"] == wantPaid
		for _, st := range unfinished {
			if o[st] != 0 {
				done = false
			}
		}
		if done {
			fmt.Printf("\nback office: %v\nverified: %d successful payments match, nothing unfinished (back office caught up %.0fs after the last payment)\n",
				o, wantPaid, time.Since(start).Seconds())
			return nil
		}
		if time.Since(start) > wait {
			return fmt.Errorf("after %s the back office shows %v, loadgen was told %d payments succeeded", wait, last, wantPaid)
		}
		time.Sleep(time.Second)
	}
}

func overview(console, token string) (map[string]int64, error) {
	req, _ := http.NewRequest("GET", strings.TrimRight(console, "/")+"/api/overview", nil)
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	var o struct {
		TxnsByState map[string]int64 `json:"txnsByState"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&o); err != nil {
		return nil, err
	}
	return o.TxnsByState, nil
}

// openLoop runs each arrival rate for dur and prints a table, then names the
// highest rate that kept up. It verifies against the back office afterwards.
func openLoop(client payClient, cell txnid.Cell, rates string, accounts int, minor int64, dur, timeout time.Duration,
	maxInflight int64, p50Limit time.Duration, console, token string, wait time.Duration, tolerant bool) {
	fmt.Println(openHeader())
	var sent, paid, answered int64
	var best float64
	for _, f := range strings.Split(rates, ",") {
		rate, err := strconv.ParseFloat(strings.TrimSpace(f), 64)
		if err != nil || rate <= 0 {
			fmt.Fprintln(os.Stderr, "bad -rates:", f)
			os.Exit(2)
		}
		r := runOpen(client, cell, rate, accounts, minor, dur, timeout, maxInflight)
		sent += r.sent
		paid += r.paid
		answered += r.done()
		mark := ""
		if r.keptUp(p50Limit) {
			best = rate
		} else {
			mark = "  <- did not keep up"
		}
		fmt.Println(r.line() + mark)
	}
	if best > 0 {
		fmt.Printf("\nhighest rate that kept up (every arrival answered, none shed, median wait within %s): %.0f payments per second\n", p50Limit, best)
	} else {
		fmt.Println("\nno rate kept up")
	}
	if console == "" {
		return
	}
	// Open loop always verifies tolerantly: a request that timed out here may
	// still have been processed, so the back office can hold more than we saw.
	_ = tolerant
	if err := verifyTolerant(console, token, sent, answered, paid, wait); err != nil {
		fmt.Println("VERIFY FAILED:", err)
		os.Exit(1)
	}
}

// verifyTolerant is verify for a run where some requests got no answer (an
// overload, or an injected failure). A payment the client saw as unknown may
// have gone through, so the back office may hold more successes than the client
// saw, never fewer; it must hold every payment that was answered; and never more
// transactions than were sent. Nothing may be left unfinished once it has caught
// up. The back office reads events behind the switch, so this waits for it.
func verifyTolerant(console, token string, sent, answered, clientPaid int64, wait time.Duration) error {
	unfinished := []string{"TXN_STATE_DEEMED", "TXN_STATE_INITIATED", "TXN_STATE_VALIDATED", "TXN_STATE_DEBIT_HELD", "TXN_STATE_CREDIT_SENT", "TXN_STATE_CAPTURED", "TXN_STATE_REVERSAL_PENDING", "TXN_STATE_REVERSING"}
	start := time.Now()
	for {
		o, err := overview(console, token)
		if err != nil {
			return err
		}
		var total, open int64
		for _, n := range o {
			total += n
		}
		for _, st := range unfinished {
			open += o[st]
		}
		if open == 0 && o["TXN_STATE_SUCCESS"] >= clientPaid && total >= answered && total <= sent && total > 0 {
			fmt.Printf("\nback office: %v\nverified: %d transactions of %d sent, %d successful (the client saw %d paid; the rest were unknown to it and resolved), nothing unfinished (caught up %.0fs after the last payment)\n",
				o, total, sent, o["TXN_STATE_SUCCESS"], clientPaid, time.Since(start).Seconds())
			return nil
		}
		if time.Since(start) > wait {
			return fmt.Errorf("after %s the back office shows %v; sent %d, answered %d, client saw %d paid, %d unfinished", wait, o, sent, answered, clientPaid, open)
		}
		time.Sleep(time.Second)
	}
}
