# Contributing

1. Read `docs/GUIDE.md`, then `docs/DECISIONS.md` before changing a design. A choice that is hard to undo needs a decision record (ADR).
2. You need Docker, `buf` and Go 1.23 (Go fetches the right version itself).
3. Before a pull request, run `make fmt` (it should list nothing), `make vet` and `make test`. For storage changes, run `make test-pg`. For changes in `api/`, run `make lint` and `make breaking`.
4. A bug fix comes with a test that fails without it.
5. The rules under "Rules to keep" in `docs/BUILD_YOUR_OWN.md` are not negotiable.
6. Never commit a secret. New settings go in `.env.example`.

Found a security problem? Do not open a public issue; use **Security → Report a vulnerability** on the repository's GitHub page.

Contributions are accepted under the Apache License 2.0, the project's licence.
