package autonomy

import "github.com/ayushks1ngh/npci/core/evalsign"

func evalRows(r EvalReport) []evalsign.Row {
	rows := make([]evalsign.Row, 0, len(r.ByCapability))
	for k, v := range r.ByCapability {
		rows = append(rows, evalsign.Row{Capability: k, Cases: v.Cases, Passed: v.Passed, Abstentions: v.Abstentions, AbstentionsOK: v.AbstentionsPassed})
	}
	return rows
}

// SignEval is the evaluation runner's attestation of a report (see core/evalsign).
func SignEval(key []byte, r EvalReport) string {
	return evalsign.Sign(key, r.Fingerprint, r.Model, r.At, evalRows(r))
}

func validEvalSignature(key []byte, r EvalReport, sig string) bool {
	return evalsign.Valid(key, sig, r.Fingerprint, r.Model, r.At, evalRows(r))
}
