# OpenUPI landing site

Live at https://agentgrid.site (Vercel project `openupi`; `www` and `http` redirect there).

The public website: one static page (`index.html`, `styles.css`, `main.js`), no build step. It works
on any static host; `vercel.json` sets clean URLs and caching for Vercel.

## Preview locally
```sh
cd site && python3 -m http.server 8787
```
Then open http://localhost:8787.

## Deploy to Vercel
Every push to `main` deploys this folder to production. The Vercel project `openupi` is linked to
the GitHub repository with **Root Directory** `site`, framework **Other**, no build or install
command and output directory `.`. Without the root directory, Vercel builds the repository root,
finds the Go code under `api/`, tries to turn it into serverless functions and fails.

Deploy by pushing. In an emergency, `npx vercel deploy --prod` from the **repository root** also
works: the root `.vercelignore` is an allow-list that uploads only `site/`, never `credentials/` or
any `.env` file. From this folder it fails ("Root Directory site does not exist").

## Custom domain on Cloudflare
In Vercel: **Project → Settings → Domains → Add**, for example `agentgrid.site` and `www.agentgrid.site`.
In Cloudflare DNS, add the records Vercel shows (an `A` record to Vercel's address for the apex, a
`CNAME` to `cname.vercel-dns.com` for `www`), with the proxy **off** (grey cloud), so Vercel can
issue the certificate.

## Settings in the page
- `<meta name="openupi:app">` in `index.html`: the payment app's address (now
  `https://app.agentgrid.site`). Every link with `data-app="/path"` points to that address plus the
  path ("Log in" → `/login`, "Sign up" → `/login#signup`). While empty, those links are hidden.
- `?v=` on the stylesheet and script links: raise it after changing either file, so browsers fetch
  the new one.

## Changing the content
The repeated content lives as data at the top of `main.js`:
- `MENU`: the nav dropdowns and the phone menu, both rendered from this one list. An item without
  `href` shows as plain text marked "soon". `index.html` keeps plain top-level links for readers
  without JavaScript.
- `ART`: the small animated drawings on the menu cards.
- `VIZ`: the live visual in each feature card; a card picks one with `data-viz="…"` in `index.html`.
- `RUNS` (hero trace), `LEVELS` (autonomy ladder) and `SDK` (code tabs).
