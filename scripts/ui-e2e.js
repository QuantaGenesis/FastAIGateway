/* UI e2e for fastgateway admin. Requires the gateway running on :8080. */
const puppeteer = require("puppeteer-core");

const BASE = "http://127.0.0.1:8080";
const PASSWORD = process.env.FG_PW;
const sleep = (ms) => new Promise((r) => setTimeout(r, ms));

(async () => {
  const browser = await puppeteer.launch({
    executablePath: "/usr/bin/chromium",
    headless: "new",
    args: ["--no-sandbox", "--disable-gpu", "--disable-dev-shm-usage"],
  });
  const page = await browser.newPage();
  await page.setViewport({ width: 1280, height: 900 });

  const errors = [];
  page.on("console", (m) => { if (m.type() === "error") errors.push("console: " + m.text()); });
  page.on("pageerror", (e) => errors.push("pageerror: " + e.message));
  page.on("requestfailed", (r) => errors.push("reqfail: " + r.url() + " " + (r.failure() || {}).errorText));
  page.on("response", (r) => { if (r.status() === 401) console.log("[401]", r.url()); });

  const results = [];
  const check = (name, ok, extra) => { results.push({ name, ok: !!ok, extra: extra || "" }); };

  // 1. unauthenticated → login page
  await page.goto(BASE + "/admin", { waitUntil: "networkidle0" });
  await sleep(300);
  check("login form shown when unauthenticated", await page.$(".login-card"));
  check("app shell hidden when unauthenticated", !(await page.$(".shell")));
  await page.screenshot({ path: "/tmp/uitest/01-login.png" });

  // 2. wrong password → inline error
  await page.type(".login-card input[type=password]", "wrong-password");
  await page.click(".login-card button[type=submit]");
  await sleep(500);
  const errText = await page.$eval(".error-text", (el) => el.textContent).catch(() => "");
  check("wrong password shows error", errText.includes("Wrong password"), errText);

  // 3. correct password → dashboard shell
  await page.$eval(".login-card input[type=password]", (el) => (el.value = ""));
  await page.type(".login-card input[type=password]", PASSWORD);
  await page.click(".login-card button[type=submit]");
  await page.waitForSelector(".shell", { timeout: 5000 });
  await page.waitForFunction(() => document.querySelector(".topbar-title h1")?.textContent === "Dashboard", { timeout: 5000 });
  check("login → dashboard", true);
  check("sidebar has 6 nav items", (await page.$$(".nav-item")).length === 6);
  await sleep(700);
  await page.screenshot({ path: "/tmp/uitest/02-dashboard.png", fullPage: true });

  // 4. providers page → cards (DB has 1 provider from earlier smoke test)
  await page.goto(BASE + "/admin#/providers", { waitUntil: "domcontentloaded" });
  await page.waitForSelector(".provider-card", { timeout: 5000 });
  const pcName = await page.$eval(".pc-name", (el) => el.textContent);
  check("provider card renders", pcName.length > 0, pcName);
  await page.screenshot({ path: "/tmp/uitest/03-providers.png" });

  // 5. provider detail → keys + models panels
  await page.click(".provider-card");
  await page.waitForSelector(".card-title h3", { timeout: 5000 });
  await sleep(400);
  const titles = await page.$$eval(".card-title h3", (els) => els.map((e) => e.textContent));
  check("provider detail shows keys + models", titles.some((t) => t.includes("API keys")) && titles.some((t) => t === "Models"), titles.join(" | "));
  await page.screenshot({ path: "/tmp/uitest/04-provider-detail.png", fullPage: true });

  // 5b. add-keys modal opens with Bulk/Single tabs
  await page.$$eval(".card", (cards) => {
    const kc = cards.find((c) => c.querySelector(".card-title h3")?.textContent.includes("API keys"));
    kc.querySelector(".card-title .btn.primary").click();
  });
  await page.waitForSelector(".modal", { timeout: 3000 });
  check("add-keys modal opens", true);
  check("bulk textarea present", await page.$(".modal .textarea"));
  await page.click(".modal .form-row button:nth-child(2)") // "Single key" tab
    .catch(() => {});
  await sleep(150);
  check("single key input present", await page.$('.modal input[placeholder*="sk-"]'));
  await page.screenshot({ path: "/tmp/uitest/05-add-keys.png" });
  await page.click(".modal-head .x-btn");

  // 6. combos page → combo card with strategy badge; test-plan modal
  await page.goto(BASE + "/admin#/combos", { waitUntil: "domcontentloaded" });
  await page.waitForSelector(".card .mono", { timeout: 5000 });
  check("combo card renders", (await page.$$eval(".badge", (bs) => bs.map((b) => b.textContent).join(" "))).includes("round_robin"));
  await page.screenshot({ path: "/tmp/uitest/06-combos.png" });
  const testBtn = await page.evaluateHandle(() => {
    const btns = [...document.querySelectorAll("button")];
    return btns.find((b) => b.textContent.includes("Test"));
  });
  await testBtn.asElement().click();
  await page.waitForSelector(".modal table", { timeout: 5000 });
  const planRows = (await page.$$(".modal table tbody tr, .modal table tr")).length;
  check("combo test plan shows steps", planRows >= 2, planRows + " rows");
  await page.screenshot({ path: "/tmp/uitest/07-combo-test.png" });
  await page.click(".modal-head .x-btn");

  // 7. create-combo builder (strategy radio cards)
  await page.evaluate(() => {
    const btns = [...document.querySelectorAll("button")];
    btns.find((b) => b.textContent.includes("Create combo")).click();
  });
  await page.waitForSelector(".modal.wide", { timeout: 3000 });
  const strategyCards = await page.$$(".modal .strategy-card");
  check("builder shows 9 strategy cards", strategyCards.length === 9, strategyCards.length);
  await page.screenshot({ path: "/tmp/uitest/08-combo-builder.png" });
  await page.click(".modal-head .x-btn");

  // 8. API keys page → table + create modal + copy after reload
  await page.goto(BASE + "/admin#/keys", { waitUntil: "domcontentloaded" });
  await page.waitForSelector(".table-panel table", { timeout: 5000 });
  check("api keys table renders", true);
  await page.screenshot({ path: "/tmp/uitest/09-keys.png" });
  await page.evaluate(() => {
    [...document.querySelectorAll("button")].find((b) => b.textContent.includes("Create API key")).click();
  });
  await page.waitForSelector(".modal", { timeout: 3000 });
  await page.type('.modal input[placeholder*="my-app"]', "e2e-test-key");
  await page.evaluate(() => {
    const foot = [...document.querySelectorAll(".modal-foot button")];
    foot.find((b) => b.textContent.includes("Create key")).click();
  });
  await page.waitForSelector(".secret-box", { timeout: 5000 });
  const secret = await page.$eval(".secret-box .input", (el) => el.value);
  check("created key shown in modal", secret.startsWith("fg-") && secret.length > 40);
  await page.click(".modal-foot .btn");
  await sleep(300);
  const keyNames = await page.$$eval(".table-panel td", (tds) => tds.map((t) => t.textContent));
  check("new key listed", keyNames.some((t) => t.includes("e2e-test-key")));

  await page.reload({ waitUntil: "networkidle0" });
  await page.waitForSelector(".table-panel table");
  await browser.defaultBrowserContext().overridePermissions(BASE, ["clipboard-read", "clipboard-write"]);
  await page.evaluate((prefix) => {
    const row = [...document.querySelectorAll(".table-panel tr")].find((r) => r.textContent.includes(prefix));
    [...row.querySelectorAll("button")].find((b) => b.textContent.trim() === "Copy key").click();
  }, secret.slice(0, 8));
  await page.waitForFunction(() => [...document.querySelectorAll(".table-panel button")].some((b) => b.textContent.trim() === "Copied"));
  check("copy returns the full original key after reload", await page.evaluate(() => navigator.clipboard.readText()) === secret);

  // 8b. playground → selectors, default message, one real chat round trip
  await page.goto(BASE + "/admin#/playground", { waitUntil: "domcontentloaded" });
  await page.waitForSelector(".pg-grid select", { timeout: 5000 });
  const pgMsg = await page.$eval(".pg-grid textarea", (el) => el.value);
  check("playground message defaults to Hello", pgMsg === "Hello", pgMsg);
  const pgReady = await page.evaluate(() => {
    const selects = [...document.querySelectorAll(".pg-grid select")];
    return selects.length === 3 && selects.every((s) => s.selectedOptions[0] && !s.selectedOptions[0].textContent.includes("No "));
  });
  if (pgReady) {
    await page.evaluate(() => {
      [...document.querySelectorAll("button")].find((b) => b.textContent.trim() === "Send").click();
    });
    await page.waitForSelector(".pg-lat .badge", { timeout: 15000 });
    const pgRes = await page.evaluate(() => ({
      status: document.querySelector(".pg-lat .badge")?.textContent || "",
      rawBlocks: document.querySelectorAll("pre.example-code").length,
    }));
    check("playground round trip renders raw request/output",
      /^HTTP \d{3}$/.test(pgRes.status) && pgRes.rawBlocks >= 3, JSON.stringify(pgRes));
    await page.screenshot({ path: "/tmp/uitest/10-playground.png", fullPage: true });
  } else {
    console.log("SKIP  playground send (needs a combo and an API key in the DB)");
  }

  // 9. auth guard: log out server-side, reload → boot must land on login
  await page.evaluate(() => fetch("/admin/api/logout", { method: "POST" }));
  await page.evaluate(() => sessionStorage.removeItem("fg_authed"));
  await page.reload({ waitUntil: "domcontentloaded" });
  await sleep(600);
  check("invalid session → login page", await page.$(".login-card"));
  await page.screenshot({ path: "/tmp/uitest/11-guard.png" });

  // report
  let failed = 0;
  for (const r of results) {
    console.log((r.ok ? "PASS" : "FAIL") + "  " + r.name + (r.ok ? "" : "  → " + r.extra));
    if (!r.ok) failed++;
  }
  const realErrors = errors.filter((e) => !e.includes("favicon") && !e.includes("401")); // 401 = deliberate wrong-password probe
  console.log("\nbrowser errors:", realErrors.length ? "\n  " + realErrors.join("\n  ") : "none");
  console.log(failed === 0 && realErrors.length === 0 ? "\nALL-UI-CHECKS-PASSED" : `\n${failed} CHECK(S) FAILED`);
  await browser.close();
  process.exit(failed === 0 && realErrors.length === 0 ? 0 : 1);
})().catch((e) => { console.error("FATAL:", e); process.exit(1); });
