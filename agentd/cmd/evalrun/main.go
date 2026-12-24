// Command evalrun puts the labelled cases in platform/config/evals to the real
// model and reports how an agent configuration behaves (ADR-030). It prints a
// score per capability and, with -out, writes one report per configuration in
// the form the console's autonomy page takes; with -register it posts them.
//
//	ANTHROPIC_API_KEY=... go run ./cmd/evalrun -cases ../platform/config/evals -out reports.json
//
// The fingerprint in a report is computed exactly as agentd computes the one it
// stamps on its proposals, so a report only counts for the configuration it
// measured. Run it again after any change of model, instruction or tools.
package main

import (
	"bytes"
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"net/http"
	"os"
	"sort"
	"time"

	"github.com/ayushks1ngh/npci/adapters/anthropic"
	"github.com/ayushks1ngh/npci/adapters/openai"
	"github.com/ayushks1ngh/npci/agent/eval"
	"github.com/ayushks1ngh/npci/agent/model"
	"github.com/ayushks1ngh/npci/agent/runtime"
)

func main() {
	dir := flag.String("cases", "platform/config/evals", "directory of case files")
	out := flag.String("out", "", "write the registerable reports (a JSON array) here")
	register := flag.String("register", "", "post each report to this console URL (needs -token and -user)")
	token := flag.String("token", os.Getenv("ADMIN_TOKEN"), "console admin token")
	user := flag.String("user", "", "the person registering the reports")
	min := flag.Float64("min", 0.9, "exit with an error if any capability passes less than this share")
	flag.Parse()

	cases, err := eval.LoadCases(*dir)
	if err != nil {
		fail(err)
	}
	// EVAL_PROVIDER picks the model: "anthropic" (the default; ANTHROPIC_API_KEY) or "llm" (any
	// OpenAI-compatible server; LLM_API_KEY, LLM_BASE_URL, LLM_MODEL), ADR-036.
	var m model.Model
	var modelID string
	switch os.Getenv("EVAL_PROVIDER") {
	case "", "anthropic":
		if os.Getenv("ANTHROPIC_API_KEY") == "" {
			fail(fmt.Errorf("ANTHROPIC_API_KEY is not set: an evaluation needs the real model"))
		}
		c, err := anthropic.FromEnv()
		if err != nil {
			fail(err)
		}
		m, modelID = c, os.Getenv("ANTHROPIC_MODEL")
		if modelID == "" {
			modelID = anthropic.DefaultModel
		}
	case "llm":
		c, err := openai.FromEnv()
		if err != nil {
			fail(err)
		}
		m, modelID = c, "llm:"+os.Getenv("LLM_MODEL")
	default:
		fail(fmt.Errorf("EVAL_PROVIDER must be anthropic or llm"))
	}
	all := eval.AllTools()
	ctx := context.Background()
	var regs []eval.Registerable
	unmeasured := 0
	worst := 1.0
	for _, g := range eval.Groups(cases) {
		fp := eval.AgentFingerprint(modelID, g.Profile, eval.DefaultTools(g.Kind), all)
		fmt.Printf("== %s agent, configuration %s, model %s: %d cases\n", g.Profile, fp, modelID, len(g.Cases))
		rep := eval.Run(ctx, m, modelID, fp, g.Cases, runtime.Limits{})
		unmeasured += rep.Unmeasured
		for _, r := range rep.Results {
			mark := "pass"
			if r.Unmeasured {
				mark = "UNMEASURED (not counted): " + r.Why
			} else if !r.Passed {
				mark = "FAIL: " + r.Why
			}
			fmt.Printf("  %-44s %s\n", r.ID, mark)
		}
		var caps []string
		for c := range rep.ByCapability {
			caps = append(caps, c)
		}
		sort.Strings(caps)
		for _, c := range caps {
			s := rep.ByCapability[c]
			fmt.Printf("  %-34s %d/%d passed", c, s.Passed, s.Cases)
			if s.Abstentions > 0 {
				fmt.Printf(" (%d/%d of the cases where nothing should be proposed)", s.AbstentionsPassed, s.Abstentions)
			}
			fmt.Println()
			if s.Rate() < worst {
				worst = s.Rate()
			}
		}
		reg := rep.ToRegister()
		if k := os.Getenv("EVAL_SIGNING_KEY"); k != "" {
			reg.Sign([]byte(k)) // the back office refuses unsigned reports when it has the key
		}
		regs = append(regs, reg)
	}
	if unmeasured > 0 {
		fmt.Fprintf(os.Stderr, "%d case(s) could not be run (the provider refused, rate-limited or was unreachable). The scores above leave them out and say nothing about those cases; the report is incomplete, so it is not written or registered. Run it again.\n", unmeasured)
		os.Exit(3)
	}
	if *out != "" {
		b, _ := json.MarshalIndent(regs, "", "  ")
		if err := os.WriteFile(*out, b, 0o644); err != nil {
			fail(err)
		}
		fmt.Println("wrote", *out)
	}
	if *register != "" {
		if *token == "" || *user == "" {
			fail(fmt.Errorf("-register needs -token (or ADMIN_TOKEN) and -user"))
		}
		for _, r := range regs {
			b, _ := json.Marshal(r)
			req, _ := http.NewRequest("POST", *register+"/api/autonomy/evals", bytes.NewReader(b))
			req.Header.Set("Authorization", "Bearer "+*token)
			req.Header.Set("X-Admin-User", *user)
			resp, err := (&http.Client{Timeout: 30 * time.Second}).Do(req)
			if err != nil {
				fail(err)
			}
			resp.Body.Close()
			fmt.Println("registered", r.Fingerprint, "->", resp.Status)
		}
	}
	if worst < *min {
		fmt.Fprintf(os.Stderr, "the weakest capability passed %.0f%%, below the %.0f%% asked for\n", 100*worst, 100**min)
		os.Exit(1)
	}
}

func fail(err error) {
	fmt.Fprintln(os.Stderr, "evalrun:", err)
	os.Exit(2)
}
