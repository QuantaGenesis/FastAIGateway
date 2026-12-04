/* pages.js — all views. FG.pages[name] = { title, sub, render(params) }. */
(() => {
  const { h, api } = FG;
  FG.pages = {};

  /* ================= LOGIN ================= */
  FG.pages.login = {
    bare: true,
    render() {
      const err = FG.formError();
      const pw = h("input", { class: "input", type: "password", placeholder: "Admin password", autofocus: "" });
      const btn = h("button", { class: "btn primary", type: "submit" }, "Sign in");
      const submit = async (e) => {
        e.preventDefault();
        err.hide();
        if (!pw.value) { err.show("Enter the admin password."); return; }
        FG.withSpinner(btn, true, "Signing in…");
        try {
          await api.post("/login", { password: pw.value });
          FG.session.setAuthed(true);
          location.hash = "#/dashboard";
        } catch (ex) {
          err.show(ex.status === 401 ? "Wrong password. Try again." : "Login failed: " + ex.message);
          FG.withSpinner(btn, false);
        }
      };
      pw.addEventListener("keydown", (e) => { if (e.key === "Enter") submit(e); });
      btn.addEventListener("click", submit);
      return h("div", { class: "login-wrap" },
        h("div", { class: "login-card" },
          h("div", { class: "card" },
            h("div", { class: "login-brand" },
              h("div", { class: "brand-logo" }, "f"),
              h("div", null,
                h("h1", null, "fastgateway"),
                h("p", null, "Sign in to manage providers, routing and keys"))),
            h("form", { onsubmit: submit },
              FG.field("Password", pw),
              err,
              btn))));
    },
  };

  /* ================= DASHBOARD ================= */
  FG.pages.dashboard = {
    title: "Dashboard",
    sub: "Traffic, tokens, failures and error sources across the gateway.",
    async render(content) {
      const gen = FG.renderGen;
      const root = h("div", null, h("div", { class: "loading-block" }, h("span", { class: "spinner" })));
      let range = "24h";
      let metric = "requests"; // requests | tokens | errors
      let recentFilter = "all"; // all | errors
      let auto = FG._dashAuto !== undefined ? FG._dashAuto : true;
      const cache = { stats: null, health: null, recent: null, updated: "" };

      const rangeMin = () => range === "15m" ? 15 : range === "7d" ? 10080 : 1440;
      const fmtT = (min) => {
        const d = new Date(min * 60000);
        return rangeMin() > 2880
          ? d.toLocaleDateString(undefined, { month: "short", day: "numeric" })
          : d.toLocaleTimeString([], { hour: "2-digit", minute: "2-digit" });
      };

      const kpi = (label, value, sub, errCls) =>
        h("div", { class: "kpi" },
          h("div", { class: "k-label" }, label),
          h("div", { class: "k-value" + (errCls ? " err" : "") }, value),
          sub ? h("div", { class: "k-sub" }, sub) : null);

      /* ---- chart: gridlines, axis, tooltip, rounded bars ---- */
      const chartCard = () => {
        const minutes = cache.stats.minutes || [];
        const wrap = h("div");
        if (!minutes.length) {
          wrap.append(h("div", { class: "chart" },
            h("div", { class: "c-empty" },
              FG.empty("no traffic yet", "Requests through the gateway will appear here."))));
          return h("div", { class: "card" },
            h("div", { class: "card-title" },
              h("h3", null, "Traffic"),
              h("div", { class: "side" }, metricSeg())),
            wrap);
        }
        const byMin = new Map(minutes.map((m) => [m.minute, m]));
        const nowMin = Math.floor(Date.now() / 60000);
        const series = [];
        for (let t = nowMin - rangeMin() + 1; t <= nowMin; t++) {
          const m = byMin.get(t);
          series.push(m ? { r: m.requests, e: m.errors, i: m.input_tokens, o: m.output_tokens }
                        : { r: 0, e: 0, i: 0, o: 0 });
        }
        const target = 96;
        const bs = Math.max(1, Math.ceil(series.length / target));
        const buckets = [];
        for (let i = 0; i < series.length; i += bs) {
          const b = { r: 0, e: 0, i: 0, o: 0, startMin: nowMin - rangeMin() + 1 + i };
          for (let j = i; j < Math.min(i + bs, series.length); j++) {
            b.r += series[j].r; b.e += series[j].e; b.i += series[j].i; b.o += series[j].o;
          }
          buckets.push(b);
        }
        const pick = (b) => metric === "requests" ? b.r : metric === "tokens" ? b.i + b.o : b.e;
        const rawMax = Math.max(...buckets.map(pick), 1);
        const nice = (v) => {
          if (v <= 5) return 5;
          const p = Math.pow(10, Math.floor(Math.log10(v)));
          const n = v / p;
          return (n <= 1 ? 1 : n <= 2 ? 2 : n <= 5 ? 5 : 10) * p;
        };
        const yMax = nice(rawMax);
        const el = h("div", { class: "chart" });
        const tip = h("div", { class: "chart-tip" });
        el.append(tip);
        // gridlines + value scale (right gutter)
        for (const f of [0.25, 0.5, 0.75, 1]) {
          el.append(h("div", { class: "c-grid", style: { bottom: (f * 100) + "%" } }));
          if (f === 0.5 || f === 1) {
            el.append(h("div", { class: "c-val", style: { bottom: (f * 100) + "%" } },
              FG.fmt(Math.round(yMax * f))));
          }
        }
        el.append(h("div", { class: "c-axis" }));
        const n = buckets.length;
        buckets.forEach((b, i) => {
          const total = pick(b);
          const errPart = metric === "requests" ? Math.min(b.e, b.r) : 0;
          const okPart = total - errPart;
          const hpct = (total / yMax) * 100;
          const epct = total > 0 ? (errPart / total) * 100 : 0;
          const inPct = metric === "tokens" && total > 0 ? (b.i / total) * 100 : 0;
          const head = `${fmtT(b.startMin)} – ${fmtT(b.startMin + bs - 1)}`;
          const bar = h("div", {
            class: "c-bar",
            style: {
              position: "absolute", bottom: "0",
              left: `calc((100% - 44px) * ${i / n})`,
              width: `calc((100% - 44px) / ${n} - 2px)`,
              height: Math.max(hpct, total > 0 ? 2 : 0.6) + "%",
              opacity: total > 0 ? ".82" : "1",
              borderRadius: "2.5px 2.5px 0 0",
            },
            onmouseenter: () => {
              tip.innerHTML = "";
              tip.append(
                h("div", { class: "t-head" }, head),
                h("div", null, FG.fmt(b.r) + " requests · ", h("span", { class: "t-err" }, FG.fmt(b.e) + " failed")),
                metric === "tokens"
                  ? h("div", null,
                      h("span", { style: { color: "var(--success)" } }, FG.fmt(b.i) + " in"),
                      " · ",
                      h("span", { style: { color: "var(--info)" } }, FG.fmt(b.o) + " out"))
                  : h("div", { class: "muted" }, FG.fmt(b.i + b.o) + " tokens (in + out)"));
              const er = el.getBoundingClientRect();
              const br = bar.getBoundingClientRect();
              tip.style.left = Math.max(60, Math.min(er.width - 60, br.left - er.left + br.width / 2)) + "px";
              tip.style.opacity = "1";
            },
            onmouseleave: () => { tip.style.opacity = "0"; },
          });
          if (metric === "tokens" && total > 0) {
            // stacked: input (green) at the base, output (blue) on top
            bar.append(
              h("div", { style: { position: "absolute", bottom: "0", left: "0", width: "100%", height: inPct + "%", background: "var(--success)", borderRadius: "2.5px 2.5px 0 0" } }));
            if (inPct < 100) {
              bar.append(
                h("div", { style: { position: "absolute", bottom: inPct + "%", left: "0", width: "100%", height: (100 - inPct) + "%", background: "var(--info)", borderRadius: "2.5px 2.5px 0 0" } }));
            }
          } else if (errPart > 0 && okPart > 0) {
            bar.append(
              h("div", { style: { position: "absolute", inset: "0", background: "rgba(250,250,250,.8)", borderRadius: "2.5px 2.5px 0 0" } }),
              h("div", { style: { position: "absolute", bottom: "0", left: "0", width: "100%", height: epct + "%", background: "var(--error)", borderRadius: "2.5px 2.5px 0 0" } }));
          } else if (total > 0) {
            bar.style.background = metric === "errors" ? "var(--error)" : "rgba(250,250,250,.8)";
          } else {
            bar.style.background = "var(--surface-3)";
            bar.style.opacity = "1";
          }
          el.append(bar);
        });
        wrap.append(el,
          h("div", { class: "c-x" },
            h("span", null, fmtT(buckets[0].startMin)),
            h("span", null, "now")));
        const legend =
          metric === "requests"
            ? h("div", { class: "chart-legend" },
                h("span", { class: "legend-item" }, h("span", { class: "legend-swatch", style: { background: "rgba(250,250,250,.8)" } }), "requests"),
                h("span", { class: "legend-item" }, h("span", { class: "legend-swatch", style: { background: "var(--error)" } }), "failed"))
            : metric === "errors"
              ? h("div", { class: "chart-legend" },
                  h("span", { class: "legend-item" }, h("span", { class: "legend-swatch", style: { background: "var(--error)" } }), "failed requests"))
              : h("div", { class: "chart-legend" },
                  h("span", { class: "legend-item" }, h("span", { class: "legend-swatch", style: { background: "var(--success)" } }), "input tokens"),
                  h("span", { class: "legend-item" }, h("span", { class: "legend-swatch", style: { background: "var(--info)" } }), "output tokens"));
        return h("div", { class: "card" },
          h("div", { class: "card-title" },
            h("h3", null, metric === "requests" ? "Requests per minute" : metric === "tokens" ? "Tokens per minute" : "Failed requests per minute"),
            h("div", { class: "side" }, legend, metricSeg())),
          wrap);
      };

      const metricSeg = () =>
        h("div", { class: "seg" },
          ...[["requests", "Requests"], ["tokens", "Tokens"], ["errors", "Errors"]].map(([id, label]) =>
            h("button", { class: metric === id ? "on" : "", onclick: () => { metric = id; redraw(); } }, label)));

      /* ---- breakdown: by provider ---- */
      const providerCard = () => {
        const rows = cache.stats.by_provider || [];
        const totalReq = rows.reduce((a, r) => a + r.requests, 0) || 1;
        const errCell = (r) => {
          const td = h("td", { class: "num mono", style: { color: r.errors ? "var(--error)" : null } }, FG.fmt(r.errors));
          if (r.errors > 0 && r.requests > 0) {
            td.append(h("span", { class: "faint" }, " (" + Math.round(100 * r.errors / r.requests) + "%)"));
          }
          return td;
        };
        const shareCell = (r) => {
          const pct = Math.min(100, 100 * r.requests / totalReq);
          return h("td", { class: "num" },
            h("div", { style: { display: "flex", justifyContent: "flex-end", alignItems: "center", gap: "8px" } },
              h("span", { class: "small faint mono" }, Math.round(pct) + "%"),
              h("div", { class: "share-bar" }, h("div", { style: { width: pct + "%" } }))));
        };
        const body = rows.map((r) => h("tr", null,
          h("td", { style: { fontWeight: "550" } }, r.name),
          h("td", { class: "num mono" }, FG.fmt(r.requests)),
          errCell(r),
          h("td", { class: "num mono" }, FG.fmt(r.input_tokens + r.output_tokens)),
          h("td", { class: "num mono" }, FG.money(r.cost)),
          shareCell(r)));
        return h("div", { class: "card" },
          h("div", { class: "card-title" }, h("h3", null, "Providers"),
            h("span", { class: "small faint" }, "usage attributed via routed model")),
          !rows.length
            ? h("p", { class: "muted small", style: { margin: "0" } }, "No usage in this range.")
            : h("div", { class: "table-wrap" }, h("table", { class: "table" },
                h("tr", null, h("th", null, "Provider"), h("th", { class: "num" }, "Req"), h("th", { class: "num" }, "Failed"), h("th", { class: "num" }, "Tokens"), h("th", { class: "num" }, "Cost"), h("th", { class: "num" }, "Share")),
                ...body)));
      };

      /* ---- breakdown: by API key (endpoint) ---- */
      const apiKeysCard = () => {
        const rows = cache.stats.by_endpoint || [];
        const errCell = (r) => {
          const td = h("td", { class: "num mono", style: { color: r.errors ? "var(--error)" : null } }, FG.fmt(r.errors));
          if (r.errors > 0 && r.requests > 0) {
            td.append(h("span", { class: "faint" }, " (" + Math.round(100 * r.errors / r.requests) + "%)"));
          }
          return td;
        };
        const body = rows.map((r) => h("tr", null,
          h("td", null,
            h("span", { style: { fontWeight: "550" } }, r.name),
            !r.enabled ? h("span", { class: "faint small" }, " disabled") : null),
          h("td", { class: "num mono" }, FG.fmt(r.requests)),
          errCell(r),
          h("td", { class: "num mono" }, FG.fmt(r.input_tokens + r.output_tokens)),
          h("td", { class: "num" }, r.quota_tokens > 0 ? FG.quotaBar(r.quota_used, r.quota_tokens) : h("span", { class: "faint small" }, "-")),
          h("td", { class: "num mono" }, FG.money(r.cost))));
        return h("div", { class: "card" },
          h("div", { class: "card-title" }, h("h3", null, "API keys"),
            h("span", { class: "small faint" }, "client-facing endpoint keys")),
          !rows.length
            ? h("p", { class: "muted small", style: { margin: "0" } }, "No usage in this range.")
            : h("div", { class: "table-wrap" }, h("table", { class: "table" },
                h("tr", null, h("th", null, "Key"), h("th", { class: "num" }, "Req"), h("th", { class: "num" }, "Failed"), h("th", { class: "num" }, "Tokens"), h("th", { class: "num" }, "Quota"), h("th", { class: "num" }, "Cost")),
                ...body)));
      };

      /* ---- upstream keys: per-key calls/errors/cooldowns ---- */
      const upstreamCard = () => {
        const hp = cache.health || {};
        const keys = hp.keys || [];
        const cooling = keys.filter((k) => k.cooldown_remain_ms > 0).length;
        return h("div", { class: "card" },
          h("div", { class: "card-title" },
            h("h3", null, "Upstream keys"),
            h("div", { class: "side" },
              cooling > 0 ? FG.badge(cooling + " cooling", "warning") : null,
              h("span", { class: "small faint" }, "attempt stats since start"))),
          !keys.length
            ? h("p", { class: "muted small", style: { margin: "0" } }, "No provider keys configured.")
            : h("div", { class: "table-wrap" }, h("table", { class: "table" },
                h("tr", null, h("th", null, "Provider"), h("th", null, "Key"), h("th", { class: "num" }, "Calls"), h("th", { class: "num" }, "Errors"), h("th", { class: "num" }, "Rate"), h("th", null, "Last failure"), h("th", null, "Status")),
                ...keys.slice(0, 12).map((k) => {
                  const rate = k.calls > 0 ? (100 * k.errors / k.calls) : 0;
                  const last = k.last_err_ms > 0
                    ? (k.last_status ? k.last_status + " - " : "") + FG.timeAgo(k.last_err_ms)
                    : "";
                  const cb = FG.cooldownBadge();
                  cb.update(k.cooldown_remain_ms);
                  return h("tr", null,
                    h("td", { style: { fontWeight: "550" } }, k.provider_name || "#" + k.provider_id),
                    h("td", { class: "mono muted" }, k.name),
                    h("td", { class: "num mono" }, FG.fmt(k.calls)),
                    h("td", { class: "num mono", style: { color: k.errors ? "var(--error)" : null } }, FG.fmt(k.errors)),
                    h("td", { class: "num mono", style: { color: rate >= 20 && k.calls > 2 ? "var(--error)" : rate > 0 && k.calls > 2 ? "var(--warning)" : null } }, k.calls > 0 ? rate.toFixed(rate < 10 ? 1 : 0) + "%" : "-"),
                    h("td", { class: "small muted" }, last || h("span", { class: "faint" }, "-")),
                    h("td", null, k.cooldown_remain_ms > 0 ? cb : k.status === "active" ? FG.badge("active", "success") : FG.badge(k.status, "error")));
                }))));
      };

      /* ---- models ---- */
      const modelsCard = () => {
        const rows = (cache.stats.by_model || []).slice(0, 8);
        return h("div", { class: "card" },
          h("div", { class: "card-title" }, h("h3", null, "Top models"),
            h("span", { class: "small faint" }, "top 8 by requests")),
          !rows.length
            ? h("p", { class: "muted small", style: { margin: "0" } }, "No usage in this range.")
            : h("div", { class: "table-wrap" }, h("table", { class: "table" },
                h("tr", null, h("th", null, "Model"), h("th", null, "Provider"), h("th", { class: "num" }, "Req"), h("th", { class: "num" }, "Failed"), h("th", { class: "num" }, "Tokens"), h("th", { class: "num" }, "Cost")),
                ...rows.map((r) => h("tr", null,
                  h("td", { class: "mono", style: { fontWeight: "550" } }, r.model_name),
                  h("td", { class: "muted small" }, r.provider_name || "-"),
                  h("td", { class: "num mono" }, FG.fmt(r.requests)),
                  h("td", { class: "num mono", style: { color: r.errors ? "var(--error)" : null } }, FG.fmt(r.errors)),
                  h("td", { class: "num mono" }, FG.fmt(r.input_tokens + r.output_tokens)),
                  h("td", { class: "num mono" }, FG.money(r.cost)))))));
      };

      /* ---- recent requests with error mix, TTFB stats + filter ---- */
      const recentCard = () => {
        const recent = cache.recent || [];
        const errs = recent.filter((r) => r.status >= 400);
        const byStatus = {};
        for (const e of errs) byStatus[e.status] = (byStatus[e.status] || 0) + 1;
        const shown = (recentFilter === "errors" ? errs : recent).slice(0, 15);
        const tt = recent.map((r) => r.ttfb_ms).filter((t) => t > 0).sort((a, b) => a - b);
        const ttfbStat = tt.length
          ? h("span", { class: "small faint mono" },
              "ttfb avg " + Math.round(tt.reduce((a, b) => a + b, 0) / tt.length) + "ms · p95 " + tt[Math.min(tt.length - 1, Math.floor(tt.length * 0.95))] + "ms")
          : null;
        const seg = h("div", { class: "seg" },
          ...[["all", "All"], ["errors", "Errors"]].map(([id, label]) =>
            h("button", { class: recentFilter === id ? "on" : "", onclick: () => { recentFilter = id; redraw(); } }, label)));
        return h("div", { class: "card" },
          h("div", { class: "card-title" },
            h("h3", null, "Recent requests"),
            h("div", { class: "side" },
              ttfbStat,
              ...Object.entries(byStatus).sort((a, b) => b[1] - a[1]).slice(0, 4).map(([st, cnt]) =>
                h("span", { class: "chip" + (Number(st) >= 500 || Number(st) === 0 ? " err" : "") }, st + " x" + cnt)),
              seg)),
          !recent.length
            ? h("p", { class: "muted small", style: { margin: "0" } }, "Nothing yet.")
            : h("div", { class: "table-wrap" }, h("table", { class: "table" },
                h("tr", null, h("th", null, "Time"), h("th", null, "Key"), h("th", null, "Model"), h("th", { class: "num" }, "Status"), h("th", { class: "num" }, "Attempts"), h("th", { class: "num" }, "In"), h("th", { class: "num" }, "Out"), h("th", { class: "num" }, "TTFB")),
                ...shown.map((r) => h("tr", null,
                  h("td", { class: "muted small" }, new Date(r.time_ms).toLocaleTimeString()),
                  h("td", null, r.endpoint),
                  h("td", { class: "mono" }, r.model),
                  h("td", { class: "num" }, FG.badge(String(r.status), r.status < 400 ? "success" : r.status === 429 ? "warning" : "error", false)),
                  h("td", { class: "num mono" }, r.attempts),
                  h("td", { class: "num mono" }, FG.fmt(r.input_tokens)),
                  h("td", { class: "num mono" }, FG.fmt(r.output_tokens)),
                  h("td", { class: "num mono" }, r.ttfb_ms + "ms"))))));
      };

      const autoBtn = () =>
        h("button", {
          class: "btn sm" + (auto ? " primary" : " ghost"),
          title: auto ? "Auto-refresh every 30s — click to pause" : "Auto-refresh paused — click to resume",
          onclick: () => { auto = !auto; FG._dashAuto = auto; applyAuto(); redraw(); },
        }, auto ? "Auto 30s" : "Paused");

      let autoTimer = null;
      const applyAuto = () => {
        if (FG._dashTimer) { clearInterval(FG._dashTimer); FG._dashTimer = null; }
        autoTimer = null;
        if (auto) {
          autoTimer = setInterval(() => { if (gen === FG.renderGen) load(); }, 30000);
          FG._dashTimer = autoTimer;
        }
      };

      const redraw = () => {
        if (gen !== FG.renderGen) return;
        root.innerHTML = "";
        const stats = cache.stats || { minutes: [] };
        let req = 0, errs = 0, inTok = 0, outTok = 0, cost = 0;
        for (const m of stats.minutes || []) {
          req += m.requests; errs += m.errors; inTok += m.input_tokens; outTok += m.output_tokens; cost += m.cost;
        }
        const errRate = req > 0 ? (100 * errs / req) : 0;
        const perMin = req / rangeMin();
        root.append(
          h("div", { class: "toolbar" },
            h("div", { class: "seg" },
              ...["15m", "24h", "7d"].map((r) =>
                h("button", { class: range === r ? "on" : "", onclick: () => { range = r; load(); } }, r))),
            h("span", { class: "small faint", style: { marginRight: "auto" } },
              cache.updated ? "updated " + cache.updated : ""),
            autoBtn(),
            h("button", { class: "btn ghost sm", onclick: () => load() }, FG.icons.refresh(), " Refresh")),
          h("div", { class: "kpi-grid", style: { marginBottom: "14px" } },
            kpi("Requests", FG.fmt(req), (perMin >= 100 ? FG.fmt(Math.round(perMin)) : perMin.toFixed(1)) + "/min avg"),
            kpi("Failed", FG.fmt(errs), errs > 0 ? errRate.toFixed(errRate < 10 ? 1 : 0) + "% of requests" : "none", errs > 0),
            kpi("Success rate", req > 0 ? (100 - errRate).toFixed(errRate < 10 ? 1 : 0) + "%" : "-", req + " requests served"),
            kpi("Input tokens", FG.fmt(inTok), "prompt side"),
            kpi("Output tokens", FG.fmt(outTok), "completion side"),
            kpi("Est. cost", FG.money(cost), inTok + outTok > 0 ? "$" + (cost / ((inTok + outTok) / 1e6)).toFixed(2) + " / 1M tok" : "no prices set")),
          chartCard(),
          h("div", { class: "grid2", style: { marginBottom: "14px" } },
            providerCard(), apiKeysCard()),
          h("div", { style: { marginBottom: "14px" } }, upstreamCard()),
          h("div", { class: "grid2" },
            modelsCard(), recentCard()));
      };

      const load = async () => {
        try {
          const [stats, health, recent] = await Promise.all([
            api.get("/stats?range=" + range),
            api.get("/health"),
            api.get("/recent"),
          ]);
          if (gen !== FG.renderGen) return;
          cache.stats = stats;
          cache.health = health;
          cache.recent = recent;
          cache.updated = new Date().toLocaleTimeString();
        } catch (ex) {
          if (gen !== FG.renderGen) return;
          root.innerHTML = "";
          root.append(h("div", { class: "card" },
            h("p", { class: "muted", style: { margin: "0" } }, "Failed to load dashboard: " + ex.message)));
          return;
        }
        redraw();
      };

      await load();
      if (gen !== FG.renderGen) return;
      content.append(root);
      applyAuto();
    },
  };

  /* ================= PROVIDERS LIST ================= */
  const monogram = (name, proto) =>
    h("div", { class: "pc-icon" },
      (name || "?").charAt(0).toUpperCase());

  FG.pages.providers = {
    title: "Providers",
    sub: "Upstream providers in OpenAI or Anthropic format. Click a provider to manage its keys and models.",
    async render(content) {
      const gen = FG.renderGen;
      const grid = h("div", { class: "provider-grid" });
      const reload = async () => {
        grid.innerHTML = "";
        grid.append(h("div", { class: "loading-block", style: { "grid-column": "1/-1" } }, h("span", { class: "spinner" })));
        const providers = await api.get("/providers");
        if (gen !== FG.renderGen) return;
        grid.innerHTML = "";
        if (!(providers || []).length) {
          content.querySelector(".toolbar").classList.add("hidden");
          grid.append(FG.empty("🔌", "Add your first provider",
            "Connect any OpenAI-compatible or Anthropic-compatible upstream to get started.",
            h("button", { class: "btn primary", onclick: addModal }, FG.icons.plus(), " Add provider")));
          return;
        }
        for (const { provider: p, keys } of providers) {
          const active = keys.filter((k) => k.status === "active").length;
          const cooling = keys.filter((k) => k.cooldown_remain_ms > 0).length;
          const disabled = keys.filter((k) => k.status === "disabled").length;
          const toggle = h("button", {
            class: "btn ghost sm", title: p.enabled ? "Disable provider" : "Enable provider",
            onclick: async (e) => {
              e.stopPropagation();
              p.enabled = !p.enabled;
              await api.put("/providers/" + p.id, p);
              FG.toast(p.enabled ? "Provider enabled" : "Provider disabled", "success");
              reload();
            },
          }, p.enabled ? "Disable" : "Enable");
          const card = h("div", { class: "provider-card" + (p.enabled ? "" : " disabled"), onclick: () => { location.hash = "#/providers/" + p.id; } },
            h("div", { class: "pc-head" },
              monogram(p.name, p.protocol),
              h("div", { style: { minWidth: "0" } },
                h("div", { class: "pc-name" }, p.name),
                h("div", { class: "pc-url", title: p.base_url }, p.base_url)),
              h("div", { style: { marginLeft: "auto" } }, FG.protocolChip(p.protocol))),
            h("div", { class: "pc-badges" },
              FG.badge(active + " active", active ? "success" : "warning"),
              cooling ? FG.badge(cooling + " cooling", "warning") : null,
              disabled ? FG.badge(disabled + " disabled", "") : null),
            h("div", { class: "pc-foot" },
              h("span", { class: "small faint" }, "keys: " + keys.length),
              toggle));
          grid.append(card);
        }
      };

      const addModal = () => {
        const err = FG.formError();
        let proto = "openai";
        const name = h("input", { class: "input", placeholder: "e.g. openai-main, anthropic-direct" });
        const url = h("input", { class: "input mono", value: "https://api.openai.com" });
        const auth = h("input", { class: "input", placeholder: "optional — default per protocol" });
        const fmtCard = (p, title, desc, base) => {
          const c = h("div", {
            class: "strategy-card" + (p === proto ? " selected" : ""),
            onclick: () => {
              proto = p;
              url.value = base;
              modal.overlay.querySelectorAll(".strategy-card").forEach((x) => x.classList.remove("selected"));
              c.classList.add("selected");
            },
          }, h("div", { class: "s-name" }, h("span", { class: "dot", style: { width: "8px", height: "8px", borderRadius: "50%", background: "var(--muted)", display: "inline-block" } }), title),
            h("div", { class: "s-desc" }, desc));
          return c;
        };
        const save = h("button", { class: "btn primary" }, "Create provider");
        save.addEventListener("click", async () => {
          err.hide();
          if (!name.value.trim()) { err.show("Name is required."); return; }
          if (!url.value.trim()) { err.show("Base URL is required."); return; }
          FG.withSpinner(save, true, "Creating…");
          try {
            const p = await api.post("/providers", {
              name: name.value.trim(), base_url: url.value.trim(), protocol: proto,
              auth_header: auth.value.trim(), extra_headers: {},
            });
            FG.toast("Provider created", "success");
            modal.close();
            location.hash = "#/providers/" + p.id;
          } catch (ex) {
            err.show(ex.message);
            FG.withSpinner(save, false);
          }
        });
        const modal = FG.modal("Add provider",
          h("div", null,
            FG.field("Format", h("div", { class: "strategy-grid", style: { gridTemplateColumns: "1fr 1fr" } },
              fmtCard("openai", "OpenAI", "OpenAI-compatible /v1/chat/completions", "https://api.openai.com"),
              fmtCard("anthropic", "Anthropic", "Anthropic Messages API /v1/messages", "https://api.anthropic.com"))),
            FG.field("Name", name),
            FG.field("Base URL", url, "Root of the API, without /v1/chat/completions."),
            FG.field("Auth header override", auth, "Leave empty to use the protocol default (Authorization: Bearer / x-api-key)."),
            err),
          [h("button", { class: "btn ghost", onclick: () => modal.close() }, "Cancel"), save]);
      };

      content.append(
        h("div", { class: "page-head" },
          h("div", null, h("h1", null, "Providers"), h("p", null, FG.pages.providers.sub)),
          h("div", { class: "page-actions" }, h("button", { class: "btn primary", onclick: addModal }, FG.icons.plus(), " Add provider"))),
        h("div", { class: "toolbar" }, h("span", { class: "small muted" }, "Providers with at least one active key and model are routable through combos.")),
        grid);
      await reload();
      if (gen !== FG.renderGen) return;
    },
  };

  /* ================= PROVIDER DETAIL ================= */
  FG.pages.providerDetail = {
    title: "Provider",
    async render(content, params) {
      const gen = FG.renderGen;
      const id = params[0];
      const root = h("div");
      const load = async () => {
        root.innerHTML = "";
        root.append(h("div", { class: "loading-block" }, h("span", { class: "spinner" })));
        let data, health;
        try {
          [data, health] = await Promise.all([
            api.get("/providers/" + id),
            api.get("/health").catch(() => null),
          ]);
        } catch (ex) {
          root.innerHTML = "";
          root.append(FG.empty("🚫", "Provider not found", "It may have been deleted.",
            h("button", { class: "btn", onclick: () => { location.hash = "#/providers"; } }, "Back to providers")));
          return;
        }
        if (gen !== FG.renderGen) return;
        if (health && (health.keys || []).length) {
          const byID = {};
          for (const hk of health.keys) byID[hk.id] = hk;
          data.keys = (data.keys || []).map((k) => Object.assign({}, k, {
            calls: byID[k.id] ? byID[k.id].calls : 0,
            errors: byID[k.id] ? byID[k.id].errors : 0,
            last_status: byID[k.id] ? byID[k.id].last_status : 0,
            last_err_ms: byID[k.id] ? byID[k.id].last_err_ms : 0,
          }));
        }
        root.innerHTML = "";
        root.append(headCard(data), keysCard(data), await modelsCard(data));
        if (gen !== FG.renderGen) return;
      };

      /* ---- head ---- */
      const headCard = ({ provider: p, keys }) => {
        const editBtn = h("button", { class: "btn sm", onclick: () => editModal(p) }, FG.icons.edit(), " Edit");
        const delBtn = h("button", {
          class: "btn sm danger", onclick: async () => {
            if (!(await FG.confirm("Delete provider", `Delete "${p.name}" and all its keys? Combos referencing its models will lose those steps.`, "Delete"))) return;
            await api.del("/providers/" + p.id);
            FG.toast("Provider deleted", "success");
            location.hash = "#/providers";
          },
        }, FG.icons.trash(), " Delete");
        const active = keys.filter((k) => k.status === "active").length;
        return h("div", { class: "card" },
          h("div", { style: { display: "flex", gap: "13px", alignItems: "center" } },
            monogram(p.name, p.protocol),
            h("div", { style: { flex: "1", minWidth: "0" } },
              h("div", { style: { display: "flex", gap: "9px", alignItems: "center" } },
                h("h2", null, p.name),
                FG.protocolChip(p.protocol),
                p.enabled ? null : FG.badge("disabled", "warning")),
              h("div", { class: "mono small muted", style: { marginTop: "2px" } }, p.base_url),
              p.auth_header ? h("div", { class: "small faint" }, "auth: " + p.auth_header) : null),
            h("div", { style: { display: "flex", gap: "7px" } },
              FG.badge(active + "/" + keys.length + " keys active", active ? "success" : "warning"),
              editBtn, delBtn)));
      };

      const editModal = (p) => {
        const err = FG.formError();
        const name = h("input", { class: "input", value: p.name });
        const url = h("input", { class: "input mono", value: p.base_url });
        const concurrency = h("input",{class:"input",type:"number",min:"0",value:p.max_inflight || 0});
        const auth = h("input", { class: "input", value: p.auth_header || "", placeholder: "empty = protocol default" });
        const save = h("button", { class: "btn primary" }, "Save");
        save.addEventListener("click", async () => {
          err.hide();
          if (!name.value.trim() || !url.value.trim()) { err.show("Name and base URL are required."); return; }
          try {
            p.max_inflight = Math.max(0,Number(concurrency.value));
            p.name = name.value.trim(); p.base_url = url.value.trim(); p.auth_header = auth.value.trim();
            await api.put("/providers/" + p.id, p);
            FG.toast("Provider updated", "success");
            modal.close();
            load();
          } catch (ex) { err.show(ex.message); }
        });
        const modal = FG.modal("Edit provider",
          h("div", null, FG.field("Name", name), FG.field("Base URL", url),
            FG.field("Concurrent requests (0 = unlimited)",concurrency), FG.field("Auth header override", auth), err),
          [h("button", { class: "btn ghost", onclick: () => modal.close() }, "Cancel"), save]);
      };

      /* ---- keys ---- */
      const keysCard = ({ provider: p, keys }) => {
        const table = h("table", { class: "table" });
        const checkers = []; // per-row check runners, rebuilt on render
        const renderRows = () => {
          checkers.length = 0;
          table.innerHTML = "";
          table.append(h("tr", null,
            h("th", null, "Key"), h("th", null, "Label"), h("th", null, "Status"),
            h("th", { class: "num" }, "Weight"), h("th", { class: "num" }, "RPM"), h("th", { class: "num" }, "TPM"),
            h("th", { class: "num" }, "Calls"), h("th", { class: "num" }, "Errors"), h("th", null, "Last fail"),
            h("th", { style: { textAlign: "right" } }, "")));
          if (!keys.length) {
            table.append(h("tr", null, h("td", { colspan: "10" },
              FG.empty("🔑", "No keys yet", "Add one key or paste a whole batch — one per line."))));
            return;
          }
          for (const k of keys) {
            const cd = FG.cooldownBadge();
            cd.update(k.cooldown_remain_ms);
            const statusCell = h("td", null,
              k.status === "disabled" ? FG.badge("disabled", "") : FG.badge("active", "success"),
              " ", cd);
            const toggleBtn = h("button", {
              class: "btn ghost sm",
              onclick: async () => {
                await api.put(`/providers/${p.id}/keys/${k.id}`, { status: k.status === "disabled" ? "active" : "disabled" });
                FG.toast(k.status === "disabled" ? "Key enabled" : "Key disabled", "success");
                load();
              },
            }, k.status === "disabled" ? "Enable" : "Disable");
            const kErr = k.errors || 0;
            const resEl = h("span", { style: { display: "inline-flex", marginLeft: "6px" } });
            const checkBtn = h("button", { class: "btn ghost sm", title: "Verify this key against the provider with a lightweight /v1/models call" },
              FG.icons.play(), " Check");
            const runCheck = async () => {
              FG.withSpinner(checkBtn, true, "Checking…");
              resEl.innerHTML = "";
              let ok = false;
              try {
                const r = await api.post(`/providers/${p.id}/keys/${k.id}/check`);
                ok = !!r.ok;
                resEl.append(ok
                  ? FG.badge("✓ " + r.status + (r.detail ? " · " + r.detail : "") + " · " + r.latency_ms + "ms", "success", false)
                  : FG.badge("✗ " + (r.status || "err") + " · " + (r.detail || "failed"), "error", false));
              } catch (ex) {
                resEl.append(FG.badge("✗ " + ex.message, "error", false));
              }
              FG.withSpinner(checkBtn, false);
              return ok;
            };
            checkBtn.addEventListener("click", runCheck);
            checkers.push(runCheck);
            table.append(h("tr", null,
              h("td", null, keyChip("key #" + k.id)),
              h("td", { class: "muted" }, k.name || "—"),
              statusCell,
              h("td", { class: "num" }, k.weight),
              h("td", { class: "num" }, k.rpm_limit || "∞"),
              h("td", { class: "num" }, k.tpm_limit || "∞"),
              h("td", { class: "num mono" }, FG.fmt(k.calls || 0)),
              h("td", { class: "num mono", style: { color: kErr ? "var(--error)" : null } }, FG.fmt(kErr)),
              h("td", { class: "small muted" }, k.last_err_ms > 0 ? (k.last_status || "") + " " + FG.timeAgo(k.last_err_ms) : "—"),
              h("td", { style: { textAlign: "right", whiteSpace: "nowrap" } },
                checkBtn, resEl, " ",
                toggleBtn, " ",
                h("button", {
                  class: "btn sm danger", onclick: async () => {
                    if (!(await FG.confirm("Delete key", "Remove this key from the pool?", "Delete"))) return;
                    await api.del(`/providers/${p.id}/keys/${k.id}`);
                    FG.toast("Key deleted", "success");
                    load();
                  },
                }, FG.icons.trash()))));
          }
        };
        renderRows();

        const addModal = () => {
          const err = FG.formError();
          let mode = "bulk";
          const label = h("input", { class: "input", placeholder: "optional label" });
          const weight = h("input", { class: "input", type: "number", value: "1", min: "1" });
          const keyInput = h("input", { class: "input mono", placeholder: "sk-…", autocomplete: "off" });
          const bulk = h("textarea", { class: "textarea", placeholder: "one key per line\nsk-aaa…\nsk-bbb…" });
          const singleWrap = h("div", null, FG.field("API key", keyInput));
          const bulkWrap = h("div", null,
            FG.field("Keys", bulk, "One key per line. All get the same weight and label."));
          const tabs = h("div", { style: { display: "flex", gap: "6px", marginBottom: "13px" } },
            h("button", {
              class: "btn sm primary", onclick: () => { mode = "bulk"; swap(); },
            }, "Bulk import"),
            h("button", {
              class: "btn sm", onclick: () => { mode = "single"; swap(); },
            }, "Single key"));
          const swap = () => {
            tabs.querySelectorAll("button").forEach((b) => b.classList.toggle("primary", false));
            tabs.children[mode === "bulk" ? 0 : 1].classList.add("primary");
            singleWrap.classList.toggle("hidden", mode !== "single");
            bulkWrap.classList.toggle("hidden", mode !== "bulk");
          };
          swap();
          const save = h("button", { class: "btn primary" }, "Add keys");
          save.addEventListener("click", async () => {
            err.hide();
            let list = [];
            if (mode === "single") {
              if (!keyInput.value.trim()) { err.show("Enter the API key."); return; }
              list = [keyInput.value.trim()];
            } else {
              list = bulk.value.split("\n").map((s) => s.trim()).filter(Boolean);
              if (!list.length) { err.show("Paste at least one key."); return; }
            }
            FG.withSpinner(save, true, "Adding…");
            try {
              await api.post(`/providers/${p.id}/keys`, { keys: list, name: label.value.trim(), weight: parseInt(weight.value) || 1 });
              FG.toast(list.length + " key(s) added", "success");
              modal.close();
              load();
            } catch (ex) { err.show(ex.message); FG.withSpinner(save, false); }
          });
          FG.modal("Add API keys — " + p.name,
            h("div", null, tabs, singleWrap, bulkWrap,
              h("div", { class: "grid2" }, FG.field("Label", label), FG.field("Weight", weight)),
              err),
            [h("button", { class: "btn ghost", onclick: () => modal.close() }, "Cancel"), save]);
        };

        const checkAllBtn = h("button", {
          class: "btn sm", title: "Verify every key against the provider",
          onclick: async () => {
            if (!checkers.length) return;
            FG.withSpinner(checkAllBtn, true, "Checking…");
            let ok = 0;
            for (const run of checkers) {
              if (await run()) ok++;
            }
            FG.withSpinner(checkAllBtn, false);
            FG.toast(`${ok}/${checkers.length} keys valid`, ok === checkers.length ? "success" : "error");
          },
        }, FG.icons.play(), " Check all");
        return h("div", { class: "card" },
          h("div", { class: "card-title" },
            h("h3", null, "API keys ", h("span", { class: "faint" }, "(" + keys.length + ")")),
            h("div", { class: "side" },
              checkAllBtn,
              h("button", { class: "btn sm primary", onclick: addModal }, FG.icons.plus(), " Add keys"))),
          h("div", { class: "table-panel" }, table));
      };

      const keyChip = (text) => {
        const chip = h("button", { class: "chip", style: { cursor: "pointer" }, title: "Click to copy (only the id, never the secret)" },
          FG.icons.lock(), " ", text);
        chip.addEventListener("click", () => FG.copy(text, chip));
        return chip;
      };

      /* ---- models ---- */
      const modelsCard = async ({ provider: p }) => {
        const table = h("table", { class: "table" });
        let models = await api.get(`/providers/${p.id}/models`);
        const renderRows = () => {
          table.innerHTML = "";
          table.append(h("tr", null,
            h("th", null, "Model"), h("th", null, "Provider"),
            h("th", { class: "num" }, "$ / 1M in"), h("th", { class: "num" }, "$ / 1M out"),
            h("th", null, "Source"), h("th", { style: { textAlign: "right" } }, "")));
          if (!models.length) {
            table.append(h("tr", null, h("td", { colspan: "6" },
              FG.empty("📦", "No models for this provider", "Fetch the list from the provider, or add one manually."))));
            return;
          }
          for (const m of models) {
            const inPrice = h("input", { class: "input", style: { width: "76px", textAlign: "right" }, type: "number", step: "0.01", min: "0", value: m.input_price });
            const outPrice = h("input", { class: "input", style: { width: "76px", textAlign: "right" }, type: "number", step: "0.01", min: "0", value: m.output_price });
            const savePrice = async () => {
              const body = { ...m, input_price: parseFloat(inPrice.value) || 0, output_price: parseFloat(outPrice.value) || 0 };
              delete body.created_at;
              await api.put("/models/" + m.id, body);
              FG.toast("Price saved for " + m.name, "success");
            };
            inPrice.addEventListener("change", savePrice);
            outPrice.addEventListener("change", savePrice);
            table.append(h("tr", null,
              h("td", { class: "mono" }, m.name),
              h("td", { class: "muted" }, p.name),
              h("td", { class: "num" }, inPrice),
              h("td", { class: "num" }, outPrice),
              h("td", null, FG.badge(m.source, m.source === "fetched" ? "info" : "", false)),
              h("td", { style: { textAlign: "right" } },
                h("button", {
                  class: "btn sm danger", onclick: async () => {
                    if (!(await FG.confirm("Delete model", `Delete "${m.name}"? Combos using it will drop this step.`, "Delete"))) return;
                    await api.del("/models/" + m.id);
                    FG.toast("Model deleted", "success");
                    load();
                  },
                }, FG.icons.trash()))));
          }
        };

        const fetchBtn = h("button", {
          class: "btn sm primary", onclick: async () => {
            FG.withSpinner(fetchBtn, true, "Fetching…");
            try {
              const r = await api.post(`/providers/${p.id}/models/fetch`);
              FG.toast(`Fetched ${r.total} models (${r.created} new)`, "success");
              await load();
            } catch (ex) { FG.toast("Fetch failed: " + ex.message, "error"); FG.withSpinner(fetchBtn, false); }
          },
        }, FG.icons.refresh(), " Fetch models");

        const addModal = () => {
          const err = FG.formError();
          const name = h("input", { class: "input mono", placeholder: "the model id this provider expects" });
          const save = h("button", { class: "btn primary" }, "Add model");
          save.addEventListener("click", async () => {
            err.hide();
            if (!name.value.trim()) { err.show("Model name is required."); return; }
            try {
              await api.post("/models", { name: name.value.trim(), provider_id: p.id, enabled: true });
              FG.toast("Model added", "success");
              modal.close();
              load();
            } catch (ex) { err.show(ex.message); }
          });
          const modal = FG.modal("Add model — " + p.name,
            h("div", null,
              FG.field("Model name", name, "The upstream model id, e.g. gpt-4o or claude-sonnet-4-5."),
              err),
            [h("button", { class: "btn ghost", onclick: () => modal.close() }, "Cancel"), save]);
        };
        renderRows();

        return h("div", { class: "card" },
          h("div", { class: "card-title" },
            h("h3", null, "Models"),
            h("div", { style: { display: "flex", gap: "7px" } },
              fetchBtn,
              h("button", { class: "btn sm", onclick: addModal }, FG.icons.plus(), " Add model"))),
          h("div", { class: "table-panel" }, table));
      };

      await load();
      if (gen !== FG.renderGen) return;
      content.append(
        h("a", { class: "backlink", href: "#/providers" }, "← Providers"),
        root);
    },
  };

  /* ================= COMBOS ================= */
  FG.pages.combos = {
    title: "Combos",
    sub: "A combo routes a public model name to a set of providers and API keys under one strategy.",
    async render(content) {
      const gen = FG.renderGen;
      const list = h("div");
      let models = [];
      let providers = [];
      let combos = [];

      const load = async () => {
        [combos, models, providers] = await Promise.all([
          api.get("/combos"), api.get("/models"), api.get("/providers")]);
        if (gen !== FG.renderGen) return;
        render();
      };

      const provName = (id) => { const p = (providers || []).find((x) => x.provider.id === id); return p ? p.provider.name : "#" + id; };
      const modelName = (id) => { const m = (models || []).find((x) => x.id === id); return m ? m.name : "#" + id; };

      const stepChips = (c) => (c.steps || []).map((st) => {
        const keys = (st.key_ids || []).length
          ? ` ${st.key_ids.length} key${st.key_ids.length > 1 ? "s" : ""}`
          : " all keys";
        return h("span", { class: "chip" },
          provName(st.provider_id), " / ", modelName(st.model_id),
          st.weight > 1 ? ` ×${st.weight}` : "",
          h("span", { class: "faint" }, keys));
      });

      const testModal = async (c) => {
        const bodyEl = h("div", { class: "loading-block" }, h("span", { class: "spinner" }));
        const operation = h("select", { class: "select" }, ...["chat", "responses", "embeddings", "count_tokens"].map(op => h("option", { value: op }, op)));
        FG.modal("Test plan — " + c.name, h("div", null, FG.field("Operation", operation), bodyEl), null, { wide: true });
        let revision = 0;
        const refresh = async () => {
          const current = ++revision;
          try {
            const r = await api.post(`/combos/${c.id}/test?operation=${operation.value}`);
            if (current !== revision) return;
            bodyEl.innerHTML = "";
            bodyEl.classList.remove("loading-block");
            bodyEl.append(
              h("p", { class: "small muted", style: { marginTop: "0" } },
                `Candidate order for ${r.combo.strategy}, up to ${r.combo.max_attempts} attempts.`),
              h("div", { class: "table-wrap" }, h("table", { class: "table" },
                h("tr", null, h("th", null, "#"), h("th", null, "Model"), h("th", null, "Provider"),
                  h("th", null, "Keys"), h("th", { class: "num" }, "Weight"), h("th", { class: "num" }, "Latency EWMA"), h("th", null, "Health")),
                ...r.plan.map((s, i) => h("tr", null,
                  h("td", null, h("span", { class: "idx", style: { display: "inline-grid", width: "22px", height: "22px", borderRadius: "6px", background: "var(--surface-3)", placeItems: "center", fontSize: "11.5px" } }, i + 1)),
                  h("td", { class: "mono" }, s.model),
                  h("td", { class: "muted" }, s.provider, " ", FG.badge(s.protocol, s.protocol === "anthropic" ? "info" : "success", false)),
                  h("td", { class: "mono" }, s.keys, " · ", s.key_policy, " · tier ", s.tier),
                  h("td", { class: "num" }, s.weight),
                  h("td", { class: "num mono" }, s.ewma_ttfb_ms > 0 ? Math.round(s.ewma_ttfb_ms) + "ms" : "—"),
                  h("td", null, s.unavailable ? FG.badge(s.unavailable,"warning") : FG.badge(s.keys_active + " ok", s.keys_active ? "success" : "error"), " ", s.keys_cooled ? FG.badge(s.keys_cooled + " unavailable", "warning") : null))))));
          } catch (ex) {
            bodyEl.innerHTML = "";
            bodyEl.append(h("p", { class: "error-text" }, ex.message));
          }
        };
        operation.addEventListener("change", refresh);
        await refresh();
      };

      const builder = (existing) => {
        const err = FG.formError();
        const isEdit = !!existing;
        const draft = {
          name: existing ? existing.name : "",
          serves: existing ? existing.serves : "",
          strategy: existing ? existing.strategy : "failover",
          max_attempts: existing ? existing.max_attempts : 3,
          timeout_ms: existing ? existing.timeout_ms : 300000,
          steps: existing ? (existing.steps || []).map((s) => ({ ...s, key_ids: s.key_ids || [] })) : [],
        };

        const nameIn = h("input", { class: "input mono", placeholder: "e.g. main-gpt4o", value: draft.name });
        const servesIn = h("input", { class: "input mono", placeholder: 'public model name or pattern like "gpt-*"', value: draft.serves });
        const attemptsIn = h("input", { class: "input", type: "number", min: "1", max: "10", value: draft.max_attempts });
        const timeoutIn = h("input", { class: "input", type: "number", min: "1000", step: "1000", value: draft.timeout_ms });

        const strategyGrid = h("div", { class: "strategy-grid" });
        const renderStrategies = () => {
          strategyGrid.innerHTML = "";
          for (const [name, desc] of Object.entries(FG.strategyDescriptions)) {
            strategyGrid.append(h("div", {
              class: "strategy-card" + (name === draft.strategy ? " selected" : ""),
              onclick: () => { draft.strategy = name; renderStrategies(); },
            },
              h("div", { class: "s-name" }, FG.strategyBadge(name)),
              h("div", { class: "s-desc" }, desc)));
          }
        };
        renderStrategies();

        /* ---- step rows: provider → model → key subset ---- */
        const stepList = h("div");

        const providerOptions = (sel) => {
          sel.innerHTML = "";
          sel.append(h("option", { value: 0 }, "— provider —"));
          for (const p of providers) sel.append(h("option", { value: p.provider.id }, p.provider.name));
        };

        const keyCheckboxes = (st, pid) => {
          const wrap = h("div", { class: "key-picks" });
          const p = providers.find((x) => x.provider.id === pid);
          if (!p || !p.keys.length) {
            wrap.append(h("span", { class: "small faint" }, "no keys on this provider"));
            return wrap;
          }
          const all = h("label", { class: "key-pick" },
            h("input", { type: "checkbox", checked: (st.key_ids || []).length === 0 ? "" : null }),
            h("span", null, "all keys"));
          const allBox = all.querySelector("input");
          allBox.addEventListener("change", () => {
            if (allBox.checked) { st.key_ids = []; renderSteps(); }
          });
          wrap.append(all);
          for (const k of p.keys) {
            const lab = h("label", { class: "key-pick" },
              h("input", { type: "checkbox", checked: (st.key_ids || []).includes(k.id) ? "" : null }),
              h("span", null, "#" + k.id + (k.name ? " " + k.name : ""), " ", FG.badge(k.status, k.status === "active" ? "success" : "", false)));
            const box = lab.querySelector("input");
            box.addEventListener("change", () => {
              if (box.checked) {
                st.key_ids = [...new Set([...(st.key_ids || []), k.id])];
                allBox.checked = false;
              } else {
                st.key_ids = (st.key_ids || []).filter((x) => x !== k.id);
                if (st.key_ids.length === 0) { allBox.checked = true; }
              }
            });
            wrap.append(lab);
          }
          return wrap;
        };

        const renderSteps = () => {
          stepList.innerHTML = "";
          if (!draft.steps.length) {
            stepList.append(h("p", { class: "small muted", style: { margin: "4px 0 8px" } },
              "No steps yet — each step picks a provider, one of its models, and the keys to use."));
          }
          draft.steps.forEach((st, i) => {
            const provSel = h("select", { class: "select" });
            providerOptions(provSel);
            provSel.value = String(st.provider_id || 0);
            const modelSel = h("select", { class: "select mono" });
            const mine = models.filter((m) => m.provider_id === st.provider_id && m.enabled);
            if (!mine.length) {
              modelSel.append(h("option", { value: 0 }, st.provider_id ? "no models on this provider" : "pick a provider first"));
            } else {
              for (const m of mine) modelSel.append(h("option", { value: m.id }, m.name));
              if (!st.model_id || !mine.some((m) => m.id === st.model_id)) st.model_id = mine[0].id;
              modelSel.value = String(st.model_id);
            }
            provSel.addEventListener("change", () => {
              st.provider_id = parseInt(provSel.value) || 0;
              st.model_id = 0;
              st.key_ids = [];
              renderSteps();
            });
            modelSel.addEventListener("change", () => { st.model_id = parseInt(modelSel.value) || 0; });

            const w = h("input", { class: "input", type: "number", min: "1", value: st.weight, style: { width: "64px" }, onchange: (e) => { st.weight = parseInt(e.target.value) || 1; } });
            const policy = h("select", {class:"select", onchange:(e)=>{st.key_policy=e.target.value;}},
              h("option",{value:"weighted"},"Weighted rotation"),h("option",{value:"ordered"},"First available"));
            policy.value=st.key_policy || "weighted";
            const tier = h("input",{class:"input",type:"number",min:"0",value:st.tier || 0,onchange:(e)=>{st.tier=Number(e.target.value);}});
            const up = h("button", { class: "arrow-btn", disabled: i === 0 ? "" : null, onclick: () => { [draft.steps[i - 1], draft.steps[i]] = [draft.steps[i], draft.steps[i - 1]]; renderSteps(); } }, FG.icons.arrowUp());
            const down = h("button", { class: "arrow-btn", disabled: i === draft.steps.length - 1 ? "" : null, onclick: () => { [draft.steps[i + 1], draft.steps[i]] = [draft.steps[i], draft.steps[i + 1]]; renderSteps(); } }, FG.icons.arrowDown());
            stepList.append(h("div", { class: "step-row" },
              h("span", { class: "idx" }, i + 1),
              h("div", { class: "grow" },
                h("div", { class: "form-row" }, provSel, modelSel),
                keyCheckboxes(st, st.provider_id),
                h("div",{class:"form-row"},FG.field("Key selection",policy),FG.field("Tier (0 first)",tier))),
              FG.field("", w),
              up, down,
              h("button", { class: "btn ghost sm", onclick: () => { draft.steps.splice(i, 1); renderSteps(); }, title: "Remove" }, FG.icons.x())));
          });
        };
        renderSteps();

        const addStepBtn = h("button", {
          class: "btn sm", onclick: () => {
            const st = { provider_id: 0, model_id: 0, key_ids: [], weight: 1 };
            if (providers.length) st.provider_id = providers[0].provider.id;
            draft.steps.push(st);
            renderSteps();
          },
        }, FG.icons.plus(), " Add step");

        const save = h("button", { class: "btn primary" }, isEdit ? "Save changes" : "Create combo");
        save.addEventListener("click", async () => {
          err.hide();
          if (!nameIn.value.trim()) { err.show("Name is required."); return; }
          if (!servesIn.value.trim()) { err.show("The combo must serve a public model name or pattern."); return; }
          if (!draft.steps.length) { err.show("Add at least one step."); return; }
          if (draft.steps.some((s) => !s.provider_id || !s.model_id)) { err.show("Every step needs a provider and a model."); return; }
          const body = {
            name: nameIn.value.trim(), serves: servesIn.value.trim(), strategy: draft.strategy,
            enabled: isEdit ? existing.enabled : true, sticky_ttl_s: isEdit ? existing.sticky_ttl_s : 600,
            max_attempts: parseInt(attemptsIn.value) || 3, timeout_ms: parseInt(timeoutIn.value) || 300000,
            steps: draft.steps.map((s) => ({
              provider_id: s.provider_id, model_id: s.model_id,
              key_ids: s.key_ids || [], weight: s.weight || 1, key_policy: s.key_policy || "weighted", tier:s.tier || 0,
            })),
          };
          FG.withSpinner(save, true, isEdit ? "Saving…" : "Creating…");
          try {
            if (isEdit) await api.put("/combos/" + existing.id, body);
            else await api.post("/combos", body);
            FG.toast(isEdit ? "Combo updated" : "Combo created", "success");
            modal.close();
            load();
          } catch (ex) { err.show(ex.message); FG.withSpinner(save, false); }
        });

        const modal = FG.modal(isEdit ? "Edit combo — " + existing.name : "Create combo",
          h("div", null,
            h("div", { class: "grid2" },
              FG.field("Name", nameIn),
              FG.field("Serves (public model)", servesIn, "Clients request this name. Patterns like gpt-* match any prefix.")),
            h("div", { class: "divider" }),
            FG.field("Strategy", strategyGrid),
            h("div", { class: "divider" }),
            FG.field("Steps (order matters for failover / fill_first)", stepList),
            h("div", { class: "form-row", style: { marginBottom: "4px" } }, addStepBtn),
            h("div", { class: "divider" }),
            h("div", { class: "grid2" },
              FG.field("Max attempts", attemptsIn, "Across steps and keys."),
              FG.field("Total request timeout (ms)", timeoutIn)),
            err),
          [h("button", { class: "btn ghost", onclick: () => modal.close() }, "Cancel"), save],
          { wide: true });
      };

      const render = () => {
        list.innerHTML = "";
        if (!(combos || []).length) {
          list.append(FG.empty("🧩", "No combos", "A combo maps a public model name to providers, keys, and a routing strategy.",
            h("button", { class: "btn primary", onclick: () => builder(null) }, FG.icons.plus(), " Create combo")));
          return;
        }
        for (const c of combos) {
          const toggle = h("button", {
            class: "btn ghost sm", onclick: async () => {
              c.enabled = !c.enabled;
              await api.put("/combos/" + c.id, c);
              FG.toast(c.enabled ? "Combo enabled" : "Combo disabled", "success");
              load();
            },
          }, c.enabled ? "Disable" : "Enable");
          list.append(h("div", { class: "card", style: { padding: "14px 16px" } },
            h("div", { style: { display: "flex", alignItems: "center", gap: "10px", flexWrap: "wrap" } },
              h("span", { class: "mono", style: { fontWeight: "700", fontSize: "14px" } }, c.name),
              FG.badge("serves " + c.serves, "info"),
              FG.strategyBadge(c.strategy),
              c.enabled ? null : FG.badge("disabled", "warning"),
              h("span", { class: "small faint" }, `max ${c.max_attempts} attempts`),
              h("div", { style: { marginLeft: "auto", display: "flex", gap: "6px" } },
                h("button", { class: "btn sm", onclick: () => testModal(c) }, FG.icons.play(), " Test"),
                h("button", { class: "btn sm", onclick: () => builder(c) }, FG.icons.edit(), " Edit"),
                toggle,
                h("button", {
                  class: "btn sm danger", onclick: async () => {
                    if (!(await FG.confirm("Delete combo", `Delete "${c.name}"? Clients requesting "${c.serves}" will get 404s.`, "Delete"))) return;
                    await api.del("/combos/" + c.id);
                    FG.toast("Combo deleted", "success");
                    load();
                  },
                }, FG.icons.trash()))),
            h("div", { style: { display: "flex", gap: "6px", flexWrap: "wrap", marginTop: "10px" } }, stepChips(c))));
        }
      };

      content.append(
        h("div", { class: "page-head" },
          h("div", null, h("h1", null, "Combos"), h("p", null, FG.pages.combos.sub)),
          h("div", { class: "page-actions" }, h("button", { class: "btn primary", onclick: () => builder(null) }, FG.icons.plus(), " Create combo"))),
        list);
      await load();
      if (gen !== FG.renderGen) return;
    },
  };

  /* ================= API KEYS (endpoints) ================= */
  FG.pages.keys = {
    title: "API Keys",
    sub: "Client-facing keys for accessing the gateway. Hand these to your apps; they never expose upstream keys.",
    async render(content) {
      const gen = FG.renderGen;
      const panel = h("div", { class: "table-panel" });
      let combos = [];

      const flowHint = h("div", { class: "card", style: { display: "flex", alignItems: "center", gap: "9px", padding: "12px 16px", flexWrap: "wrap", marginBottom: "14px" } },
        h("span", { class: "chip" }, "your app"),
        h("span", { class: "faint" }, "→"),
        h("span", { class: "chip" }, FG.icons.keys(), " API key"),
        h("span", { class: "faint" }, "→"),
        h("span", { class: "chip" }, "fastgateway"),
        h("span", { class: "faint" }, "→"),
        h("span", { class: "chip" }, "providers"),
        h("span", { class: "small muted", style: { marginLeft: "8px" } }, "Base URL for clients:"),
        h("code", null, "http://your-host:8080/v1/chat/completions"));

      const createModal = () => {
        const err = FG.formError();
        const name = h("input", { class: "input", placeholder: "e.g. my-app, ci-pipeline" });
        const rpm = h("input", { class: "input", type: "number", min: "0", placeholder: "0 = unlimited" });
        const tpm = h("input", { class: "input", type: "number", min: "0", placeholder: "0 = unlimited" });
        const quota = h("input", { class: "input", type: "number", min: "0", placeholder: "0 = unlimited" });
        const comboSel = h("select", { class: "select" },
          h("option", { value: "0" }, "auto (route by requested model)"),
          (combos || []).map((c) => h("option", { value: c.id }, `${c.name} (serves ${c.serves})`)));
        const allowed = h("textarea", { class: "textarea", style: { minHeight: "70px" }, placeholder: "one model per line — empty allows all" });
        const save = h("button", { class: "btn primary" }, "Create key");
        save.addEventListener("click", async () => {
          err.hide();
          if (!name.value.trim()) { err.show("Name is required."); return; }
          FG.withSpinner(save, true, "Creating…");
          try {
            const r = await api.post("/endpoint-keys", {
              name: name.value.trim(),
              rpm_limit: parseInt(rpm.value) || 0, tpm_limit: parseInt(tpm.value) || 0,
              quota_tokens: parseInt(quota.value) || 0,
              default_combo_id: parseInt(comboSel.value) || 0,
              allowed_models: allowed.value.split("\n").map((s) => s.trim()).filter(Boolean),
            });
            modal.close();
            secretModal(r.key, r.endpoint.name);
            load();
          } catch (ex) { err.show(ex.message); FG.withSpinner(save, false); }
        });
        const modal = FG.modal("Create API key",
          h("div", null,
            FG.field("Name", name),
            h("div", { class: "grid3" },
              FG.field("RPM limit", rpm), FG.field("TPM limit", tpm), FG.field("Token quota", quota)),
            FG.field("Default combo", comboSel, "Pins all requests from this key to one combo. Leave on auto to route by model name."),
            FG.field("Allowed models", allowed, "Empty = all public models."),
            err),
          [h("button", { class: "btn ghost", onclick: () => modal.close() }, "Cancel"), save]);
      };

      const secretModal = (key, name) => {
        const input = h("input", { class: "input", readonly: "", value: key, onclick: (e) => e.target.select() });
        const copyBtn = h("button", { class: "btn primary", onclick: () => FG.copy(key, copyBtn) }, FG.icons.copy(), " Copy");
        const modal = FG.modal("API key created",
          h("div", { class: "secret-box" },
            h("div", { class: "warn" }, FG.icons.lock(), ` Copy and store "${name}" now — it won't be shown again.`),
            h("div", { class: "secret-row" }, input, copyBtn)),
          [h("button", { class: "btn", onclick: () => modal.close() }, "Done")]);
      };

      const load = async () => {
        const [keys, combos, stats] = await Promise.all([
          api.get("/endpoint-keys"),
          api.get("/combos"),
          api.get("/stats?range=24h").catch(() => null),
        ]);
        const usage = {};
        for (const u of (stats && stats.by_endpoint) || []) {
          usage[u.endpoint_id] = u;
        }
        if (gen !== FG.renderGen) return;
        panel.innerHTML = "";
        if (!(keys || []).length) {
          panel.append(FG.empty("🔑", "No API keys", "Create a key and point your apps at the gateway's /v1 endpoints.",
            h("button", { class: "btn primary", onclick: createModal }, FG.icons.plus(), " Create API key")));
          return;
        }
        const comboName = (id) => { const c = (combos || []).find((x) => x.id === id); return c ? c.name : null; };
        panel.append(h("table", { class: "table" },
          h("tr", null, h("th", null, "Name"), h("th", null, "Key"), h("th", null, "Routing"),
            h("th", null, "Limits"), h("th", { class: "num" }, "24h usage"), h("th", null, "Quota"), h("th", null, "Status"), h("th", { style: { textAlign: "right" } }, "")),
          ...keys.map((k) => {
            const cd = h("td");
            const toggleBtn = h("button", {
              class: "btn ghost sm", onclick: async () => {
                await api.put("/endpoint-keys/" + k.id, { enabled: !k.enabled });
                FG.toast(k.enabled ? "Key disabled" : "Key enabled", "success");
                load();
              },
            }, k.enabled ? "Disable" : "Enable");
            return h("tr", null,
              h("td", { style: { fontWeight: "600" } }, k.name),
              h("td", null, h("span", { class: "chip", title: "full key only available at creation" }, FG.icons.lock(), " ", k.key_prefix + "…")),
              h("td", null, k.default_combo_id
                ? FG.badge("→ " + (comboName(k.default_combo_id) || "#" + k.default_combo_id), "info")
                : FG.badge("auto", "", false),
                " ", (k.allowed_models || []).length ? h("span", { class: "small muted" }, `${k.allowed_models.length} models`) : h("span", { class: "small faint" }, "all models")),
              h("td", null,
                h("span", { class: "small mono" }, `rpm ${k.rpm_limit || "∞"} · tpm ${k.tpm_limit || "∞"}`)),
              h("td", { class: "num small mono" }, (() => {
                const u = usage[k.id];
                if (!u || !u.requests) return h("span", { class: "faint" }, "-");
                return h("span", null,
                  FG.fmt(u.requests) + " req",
                  u.errors ? h("span", { style: { color: "var(--error)" } }, " · " + FG.fmt(u.errors) + " fail") : null,
                  h("span", { class: "faint" }, " · " + FG.fmt(u.input_tokens + u.output_tokens) + " tok"));
              })()),
              h("td", null, FG.quotaBar(k.quota_used_tokens, k.quota_tokens)),
              h("td", null, k.enabled ? FG.badge("active", "success") : FG.badge("disabled", "")),
              h("td", { style: { textAlign: "right", whiteSpace: "nowrap" } },
                toggleBtn, " ",
                h("button", {
                  class: "btn sm danger", onclick: async () => {
                    if (!(await FG.confirm("Delete API key", `Apps using "${k.name}" will immediately lose access. Delete?`, "Delete"))) return;
                    await api.del("/endpoint-keys/" + k.id);
                    FG.toast("Key deleted", "success");
                    load();
                  },
                }, FG.icons.trash())));
          })));
      };

      content.append(
        h("div", { class: "page-head" },
          h("div", null, h("h1", null, "API Keys"), h("p", null, FG.pages.keys.sub)),
          h("div", { class: "page-actions" }, h("button", { class: "btn primary", onclick: createModal }, FG.icons.plus(), " Create API key"))),
        flowHint,
        panel);
      await load();
      if (gen !== FG.renderGen) return;
    },
  };
})();
