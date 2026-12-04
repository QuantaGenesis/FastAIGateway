# scripts/

- `ui-e2e.js` — headless-browser test of the admin UI (login gate, providers,
  provider detail + key modals, combos + test plan, API key creation + copy after
  reload, session guard). Requires: `npm i puppeteer-core`, a running
  gateway, and chromium at /usr/bin/chromium.
  Run: `FG_PW=<admin password> node scripts/ui-e2e.js`
