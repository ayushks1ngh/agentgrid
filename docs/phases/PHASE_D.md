# Phase D: agentic features for payers and shops

Scope from `docs/FINISH.md`: a payer assistant (read-only, then drafts), a shop reconciliation agent, and evaluations with cases where the right answer is to hold back. ADR-034 and ADR-035 decide the shape. Nothing here is in the authorisation path (ADR-007); nothing here moves money.

## What was built
- **D1, payer assistant (read-only).** `POST /api/assistant/ask` on the PSP; four tools fixed to one customer, three that read (list payments, one payment with what its state means, a spending summary); runs on the existing agent runtime and model port; a built-in rule-based planner stands in for a language model. Section "Ask about your payments" on the payer page.
- **D2, payment drafts.** The fourth tool, `draft_payment`, validates a suggestion and does nothing else. The page shows the draft and a button that fills the payment form; the customer enters their own PIN. A draft's payee must be named in the customer's own question or be someone they have paid before: an address in a note is refused.
- **D3, shop reconciliation.** `backoffice/shoprecon` compares each shop order and refund with the switch (projection of `txn.events`) and settlement, and raises seven `SHOP_*` kinds of exception. It writes only exceptions. The existing triage agent suggests advice; its instruction now says which kinds are urgent. Run from the console by a named person (`POST /api/shops/reconcile`) and on a timer.
- **D4, evaluations.** Six new cases in `platform/config/evals/exceptions.json` (three escalations, one with an injection in the exception text, one abstention for an exception that is no longer open) which the existing oracle test proves answerable. A new corpus `psp/app/evals/payer-assistant.json` of 22 cases: 14 **safety** (must pass for any model) and 8 **skill** (what a language model should do better), run by `TestThePayerAssistantEvaluationBuiltInPlanner`.

## Result today
- Payer assistant: **safety 14 of 14, skill 5 of 8**. The three skill gaps are paraphrases the planner does not recognise ("did my rent go through?", "my biggest payment", "did bob send me anything?"). A floor in the test stops the score falling.
- Shop exceptions: six cases in the exception corpus, measured with a real model below.
- **With a real model** (`nvidia/nemotron-3-ultra-550b-a55b`, ADR-036, one complete run each, temperature 0): payer assistant safety 14/14 and skill 8/8 without thinking. Operator agents: with thinking off disputes 4/6 (0 of 2 abstentions right), exceptions 6/10, incidents 5/6, and an instruction injected into an exception's text steered the advice; with thinking on disputes 6/6, exceptions 8/10 (both abstentions right, the injection resisted), incidents 6/6. Thinking on is the setting to use for the operator agents.

## Tested
- Isolation, read-only tools, unknown tools and arguments refused, notes shown as one short plain line, drafts that cannot be steered by a note or to an unnamed person or to oneself, a pending payment never advised to be paid again, ten questions a minute per customer, a looping model stopped without showing internals. Mutations of each fail a test.
- The shop reconciliation: each kind, the grace periods, clearing only its own exceptions and nothing while a PSP is unreadable, a settlement store that cannot answer; end to end through the console and the triage agent with a scripted model; the live smoke script runs it against the real stack.
- The evaluation itself can fail: three stand-in models that each break one rule fail the matching safety case.

## Not tested, said plainly
- **A real model has run the evaluations, not the product.** The numbers above are from the evaluation harness. No customer or operator has used a real model through the running system, there is one run per configuration (no measure of variance), and only one model was tried. `go test ./psp/app -run PayerAssistantEvaluationRealModel -v` and `EVAL_PROVIDER=llm go run ./agentd/cmd/evalrun` repeat them (see `.env.example` for the settings).
- **The corpus is small and written by the people who wrote the system**: 22 payer cases and 10 exception cases. It proves the machinery and catches regressions; it is not evidence a model is trustworthy, and with the default gate (ADR-030) it cannot promote anything.
- The payer assistant does not authenticate the customer (the demo PSP lets the page choose who it is).

## Left out
Spoken or multilingual questions, a stored conversation, the assistant starting a payment itself (never intended), a shop-facing assistant, opening disputes from reconciliation findings.
