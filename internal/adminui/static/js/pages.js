/* pages.js — all views. FG.pages[name] = { title, sub, render(content, params) }. */
(() => {
  const { h, api } = FG;
  FG.pages = {};

  /* ================= LOGIN ================= */
  FG.pages.login = {
    bare: true,
    render() {
      const err = FG.formError();
      const pw = h("input", { class: "input", type: "password", placeholder: "Admin password", autofocus: "" });
      let shown = false;
      const eyeBtn = h("button", {
        class: "input-eye", type: "button", title: "Show password",
        onclick: () => {
          shown = !shown;
          pw.type = shown ? "text" : "password";
          eyeBtn.innerHTML = "";
          eyeBtn.append(shown ? FG.icons.eyeOff() : FG.icons.eye());
        },
      }, FG.icons.eye());
      const btn = h("button", { class: "btn primary", type: "submit" }, "Sign in");
      let busy = false;
      const submit = async (e) => {
        e.preventDefault();
        if (busy) return;
        err.hide();
        if (!pw.value) { err.show("Enter the admin password."); return; }
        busy = true;
        FG.withSpinner(btn, true, "Signing in…");
        try {
          await api.post("/login", { password: pw.value });
          FG.session.setAuthed(true);
          location.hash = "#/dashboard";
        } catch (ex) {
          err.show(ex.status === 401 ? "Wrong password. Try again." : "Login failed: " + ex.message);
          FG.withSpinner(btn, false);
        } finally {
          busy = false;
        }
      };
      return h("div", { class: "login-wrap" },
        h("div", { class: "login-card" },
          h("div", { class: "card" },
            h("div", { class: "login-brand" },
              h("div", { class: "brand-logo" }, FG.icons.logo()),
              h("div", null,
                h("h1", null, "Fast AI gateway"),
                h("p", null, "Sign in to manage providers, routing and keys"))),
            h("form", { onsubmit: submit },
              FG.field("Password", h("div", { class: "input-group" }, pw, eyeBtn)),
              err,
              btn))));
    },
  };

  /* ================= DASHBOARD ================= */
  FG.pages.dashboard = {
    title: "Dashboard",
    sub: "Real-time traffic, token throughput, upstream health and error telemetry.",
    async render(content) {
      const gen = FG.renderGen;
      const root = h("div", null, h("div", { class: "loading-block" }, h("span", { class: "spinner" })));
      let range = "24h";
      let metric = "tokens"; // requests | tokens | errors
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

      const kpi = (label, value, sub, variant) =>
        h("div", { class: "kpi" + (variant === "err" ? " kpi-err" : variant === "ok" ? " kpi-ok" : "") },
          h("div", { class: "k-label" }, label),
          h("div", { class: "k-value" + (variant === "err" ? " err" : variant === "ok" ? " ok" : "") }, value),
          sub ? h("div", { class: "k-sub" }, sub) : null);

      const tokenTypes = [
        { label: "Other input", color: "#7daffa", count: (b) => b.i - b.read - b.write },
        { label: "Cache read", color: "#55c9a1", count: (b) => b.read },
        { label: "Cache write", color: "#e8ad59", count: (b) => b.write },
        { label: "Output", color: "#b39bf4", count: (b) => b.o },
      ];
      const emptyBucket = () => ({ r: 0, e: 0, i: 0, o: 0, read: 0, write: 0 });
      const addMinute = (b, m) => {
        b.r += m.requests;
        b.e += m.errors;
        b.i += m.input_tokens;
        b.o += m.output_tokens;
        b.read += m.cache_read_tokens || 0;
        b.write += m.cache_write_tokens || 0;
      };
      const tokenCount = (n) => h("span", { title: n.toLocaleString() + " tokens" }, FG.fmt(n));
      const swatch = (color) => h("span", { class: "legend-swatch", style: { background: color } });
      const tokenCard = (b) => {
        const total = b.i + b.o;
        const rate = b.i && (b.read || b.write)
          ? (100 * b.read / b.i).toLocaleString(undefined, { maximumFractionDigits: 1 }) + "%" : "—";
        return h("section", { class: "card token-card", "aria-label": "Token usage" },
          h("div", { class: "token-head" },
            h("div", null, h("h3", null, "Token usage"),
              h("div", { class: "token-total" }, tokenCount(total)),
              h("div", { class: "small muted" }, tokenCount(b.i), " input · ", tokenCount(b.o), " output")),
            h("div", { class: "token-rate", title: "Reported cache-read tokens divided by all input tokens in this range" },
              h("span", null, rate), h("div", { class: "small muted" }, "of input read from cache"))),
          h("div", { class: "token-track", "aria-hidden": "true" },
            total ? tokenTypes.map(({ color, count }) => h("span", { style: { width: (100 * count(b) / total) + "%", background: color } })) : null),
          h("div", { class: "token-legend" }, tokenTypes.map(({ label, color, count }) =>
            h("div", null, h("span", { class: "legend-item small muted" }, swatch(color), label),
              h("strong", null, tokenCount(count(b)))))),
          b.i && !b.read && !b.write ? h("p", { class: "small muted token-note" }, "No cache tokens reported in this range.") : null);
      };

      const metricSeg = () =>
        h("div", { class: "seg" },
          ...[["requests", "Requests"], ["tokens", "Tokens"], ["errors", "Errors"]].map(([id, label]) =>
            h("button", { class: metric === id ? "on" : "", type: "button", onclick: () => { metric = id; redraw(); } }, label)));

      /* ---- chart ---- */
      const chartCard = () => {
        const minutes = cache.stats.minutes || [];
        const wrap = h("div");
        if (!minutes.length) {
          wrap.append(h("div", { class: "chart" },
            h("div", { class: "c-empty" },
              FG.empty(null, "No traffic recorded yet", "Requests routed through Fast AI gateway will appear here."))));
          return h("div", { class: "card" },
            h("div", { class: "card-title" },
              h("h3", null, "Traffic telemetry"),
              h("div", { class: "side" }, metricSeg())),
            wrap);
        }
        const { from_minute: from, to_minute: end } = cache.stats;
        const bs = range === "15m" ? 1 : range === "24h" ? 15 : 120;
        const start = Math.floor(from / bs) * bs;
        const buckets = Array.from({ length: Math.floor((end - start) / bs) + 1 }, (_, i) =>
          ({ ...emptyBucket(), startMin: start + i * bs }));
        for (const m of minutes) {
          addMinute(buckets[Math.floor((m.minute - start) / bs)], m);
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
        for (const f of [0.25, 0.5, 0.75, 1]) {
          el.append(h("div", { class: "c-grid", style: { bottom: (f * 100) + "%" } }));
          if (f === 0.5 || f === 1) {
            el.append(h("div", { class: "c-val", style: { bottom: (f * 100) + "%" } },
              FG.fmt(Math.round(yMax * f))));
          }
        }
        el.append(h("div", { class: "c-val", style: { bottom: "0%" } }, "0"));
        el.append(h("div", { class: "c-axis" }));
        const n = buckets.length;
        buckets.forEach((b, i) => {
          const total = pick(b);
          const errPart = metric === "requests" ? Math.min(b.e, b.r) : 0;
          const okPart = total - errPart;
          const hpct = (total / yMax) * 100;
          const epct = total > 0 ? (errPart / total) * 100 : 0;
          const bar = h("div", {
            class: "c-bar",
            style: {
              position: "absolute", bottom: "0",
              left: `calc((100% - 48px) * ${i / n})`,
              width: `max(2px, calc((100% - 48px) / ${n} - 2px))`,
              height: Math.max(hpct, total > 0 ? 2 : 0.8) + "%",
              opacity: total > 0 ? ".9" : "1",
              borderRadius: "1px 1px 0 0",
            },
            onmouseenter: () => {
              const stamp = (min) => new Date(min * 60000).toLocaleTimeString([], {
                ...(range === "7d" ? { month: "short", day: "numeric" } : {}), hour: "2-digit", minute: "2-digit",
              });
              const head = bs === 1 ? stamp(b.startMin) : `${stamp(Math.max(from, b.startMin))} – ${stamp(Math.min(end, b.startMin + bs - 1))}`;
              tip.innerHTML = "";
              tip.append(
                h("div", { class: "t-head" }, head),
                h("div", null, FG.fmt(b.r) + " requests · ", h("span", { class: "t-err" }, FG.fmt(b.e) + " failed")),
                metric === "tokens"
                  ? h("div", null, tokenTypes.map(({ label, color, count }) =>
                      h("div", null, swatch(color), " ", label, " · ", count(b).toLocaleString())))
                  : h("div", { class: "muted" }, FG.fmt(b.i + b.o) + " tokens"));
              const er = el.getBoundingClientRect();
              const br = bar.getBoundingClientRect();
              tip.style.left = Math.max(76, Math.min(er.width - 96, br.left - er.left + br.width / 2)) + "px";
              tip.style.opacity = "1";
            },
            onmouseleave: () => { tip.style.opacity = "0"; },
          });
          if (metric === "tokens" && total > 0) {
            bar.classList.add("token-column");
            for (const { color, count } of tokenTypes) {
              const value = count(b);
              if (value) bar.append(h("span", { style: { height: (100 * value / total) + "%", background: color } }));
            }
          } else if (errPart > 0 && okPart > 0) {
            bar.append(
              h("div", { style: { position: "absolute", inset: "0", background: "var(--primary)" } }),
              h("div", { style: { position: "absolute", bottom: "0", left: "0", width: "100%", height: epct + "%", background: "var(--error)" } }));
          } else if (total > 0) {
            bar.style.background = metric === "errors" ? "var(--error)" : "var(--primary)";
          } else {
            bar.style.background = "var(--surface-3)";
          }
          el.append(bar);
        });
        const midBucket = buckets[Math.floor(buckets.length / 2)];
        wrap.append(el,
          h("div", { class: "c-x" },
            h("span", null, fmtT(buckets[0].startMin)),
            midBucket ? h("span", null, fmtT(midBucket.startMin)) : null,
            h("span", null, "now")));
        const legend =
          metric === "requests"
            ? h("div", { class: "chart-legend" },
                h("span", { class: "legend-item" }, h("span", { class: "legend-swatch", style: { background: "var(--primary)" } }), "ok"),
                h("span", { class: "legend-item" }, h("span", { class: "legend-swatch", style: { background: "var(--error)" } }), "failed"))
            : metric === "errors"
              ? h("div", { class: "chart-legend" },
                  h("span", { class: "legend-item" }, h("span", { class: "legend-swatch", style: { background: "var(--error)" } }), "failed requests"))
              : h("div", { class: "chart-legend" }, tokenTypes.map(({ label, color }) =>
                  h("span", { class: "legend-item" }, swatch(color), label)));
        const unit = bs === 1 ? "minute" : bs + " min";
        return h("div", { class: "card" },
          h("div", { class: "card-title" },
            h("h3", null, (metric === "requests" ? "Requests" : metric === "tokens" ? "Tokens" : "Failed requests") + " per " + unit),
            h("div", { class: "side" }, legend, metricSeg())),
          wrap);
      };

      const errCell = (r) => {
        const td = h("td", { class: "num mono", style: { color: r.errors ? "var(--error)" : null } }, FG.fmt(r.errors));
        if (r.errors > 0 && r.requests > 0) {
          td.append(h("span", { class: "faint" }, " (" + Math.round(100 * r.errors / r.requests) + "%)"));
        }
        return td;
      };

      /* ---- breakdown: by provider ---- */
      const providerCard = () => {
        const rows = cache.stats.by_provider || [];
        const totalReq = rows.reduce((a, r) => a + r.requests, 0) || 1;
        const shareCell = (r) => {
          const pct = Math.min(100, 100 * r.requests / totalReq);
          return h("td", { class: "num" },
            h("div", { style: { display: "flex", justifyContent: "flex-end", alignItems: "center", gap: "8px" } },
              h("span", { class: "small faint mono" }, Math.round(pct) + "%"),
              h("div", { class: "share-bar" }, h("div", { style: { width: pct + "%" } }))));
        };
        const body = rows.map((r) => h("tr", null,
          h("td", { style: { fontWeight: "600" } }, r.name),
          h("td", { class: "num mono" }, FG.fmt(r.requests)),
          errCell(r),
          h("td", { class: "num mono" }, FG.fmt(r.input_tokens + r.output_tokens)),
          h("td", { class: "num mono" }, FG.money(r.cost)),
          shareCell(r)));
        return h("div", { class: "card" },
          h("div", { class: "card-title" },
            h("h3", null, "Providers"),
            h("span", { class: "small faint" }, "by routed model")),
          !rows.length
            ? h("p", { class: "muted small", style: { margin: "0" } }, "No usage in this range.")
            : h("div", { class: "table-panel" }, h("table", { class: "table" },
                h("tr", null, h("th", null, "Provider"), h("th", { class: "num" }, "Req"), h("th", { class: "num" }, "Failed"), h("th", { class: "num" }, "Tokens"), h("th", { class: "num" }, "Cost"), h("th", { class: "num" }, "Share")),
                ...body)));
      };

      /* ---- breakdown: by API key (endpoint) ---- */
      const apiKeysCard = () => {
        const rows = cache.stats.by_endpoint || [];
        const body = rows.map((r) => h("tr", null,
          h("td", null,
            h("span", { style: { fontWeight: "600" } }, r.name),
            !r.enabled ? h("span", { class: "faint small" }, " · disabled") : null),
          h("td", { class: "num mono" }, FG.fmt(r.requests)),
          errCell(r),
          h("td", { class: "num mono" }, FG.fmt(r.input_tokens + r.output_tokens)),
          h("td", { class: "num" }, r.quota_tokens > 0 ? FG.quotaBar(r.quota_used, r.quota_tokens) : h("span", { class: "faint small" }, "—")),
          h("td", { class: "num mono" }, FG.money(r.cost))));
        return h("div", { class: "card" },
          h("div", { class: "card-title" },
            h("h3", null, "API keys"),
            h("span", { class: "small faint" }, "client endpoints")),
          !rows.length
            ? h("p", { class: "muted small", style: { margin: "0" } }, "No usage in this range.")
            : h("div", { class: "table-panel" }, h("table", { class: "table" },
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
              h("span", { class: "small faint" }, "runtime health since boot"))),
          !keys.length
            ? h("p", { class: "muted small", style: { margin: "0" } }, "No provider keys configured.")
            : h("div", { class: "table-panel" }, h("table", { class: "table" },
                h("tr", null, h("th", null, "Provider"), h("th", null, "Key"), h("th", { class: "num" }, "Calls"), h("th", { class: "num" }, "Errors"), h("th", { class: "num" }, "Err rate"), h("th", null, "Last failure"), h("th", null, "Status")),
                ...keys.slice(0, 12).map((k) => {
                  const rate = k.calls > 0 ? (100 * k.errors / k.calls) : 0;
                  const last = k.last_err_ms > 0
                    ? (k.last_status ? k.last_status + " · " : "") + FG.timeAgo(k.last_err_ms)
                    : "";
                  let statusBadge;
                  if (k.status === "disabled") {
                    statusBadge = FG.badge("disabled", "");
                  } else if (k.cooldown_remain_ms > 0) {
                    statusBadge = FG.cooldownBadge();
                    statusBadge.update(k.cooldown_remain_ms);
                  } else {
                    statusBadge = FG.badge("active", "success");
                  }
                  return h("tr", null,
                    h("td", { style: { fontWeight: "600" } }, k.provider_name || "#" + k.provider_id),
                    h("td", { class: "mono muted" }, k.name),
                    h("td", { class: "num mono" }, FG.fmt(k.calls)),
                    h("td", { class: "num mono", style: { color: k.errors ? "var(--error)" : null } }, FG.fmt(k.errors)),
                    h("td", { class: "num mono", style: { color: rate >= 20 && k.calls > 2 ? "var(--error)" : rate > 0 && k.calls > 2 ? "var(--warning)" : null } }, k.calls > 0 ? rate.toFixed(rate < 10 ? 1 : 0) + "%" : "—"),
                    h("td", { class: "small muted mono" }, last || h("span", { class: "faint" }, "—")),
                    h("td", null, statusBadge));
                }))));
      };

      /* ---- models ---- */
      const modelsCard = () => {
        const rows = (cache.stats.by_model || []).slice(0, 8);
        return h("div", { class: "card" },
          h("div", { class: "card-title" },
            h("h3", null, "Top models"),
            h("span", { class: "small faint" }, "top 8 by requests")),
          !rows.length
            ? h("p", { class: "muted small", style: { margin: "0" } }, "No usage in this range.")
            : h("div", { class: "table-panel" }, h("table", { class: "table" },
                h("tr", null, h("th", null, "Model"), h("th", null, "Provider"), h("th", { class: "num" }, "Req"), h("th", { class: "num" }, "Failed"), h("th", { class: "num" }, "Tokens"), h("th", { class: "num" }, "Cost")),
                ...rows.map((r) => h("tr", null,
                  h("td", { class: "mono", style: { fontWeight: "600" } }, r.model_name),
                  h("td", { class: "muted small" }, r.provider_name || "—"),
                  h("td", { class: "num mono" }, FG.fmt(r.requests)),
                  h("td", { class: "num mono", style: { color: r.errors ? "var(--error)" : null } }, FG.fmt(r.errors)),
                  h("td", { class: "num mono" }, FG.fmt(r.input_tokens + r.output_tokens)),
                  h("td", { class: "num mono" }, FG.money(r.cost)))))));
      };

      /* ---- recent requests ---- */
      const recentCard = () => {
        const recent = cache.recent || [];
        const errs = recent.filter((r) => r.status >= 400 || r.status === 0);
        const byStatus = {};
        for (const e of errs) byStatus[e.status] = (byStatus[e.status] || 0) + 1;
        const shown = (recentFilter === "errors" ? errs : recent).slice(0, 15);
        const tt = recent.map((r) => r.ttfb_ms).filter((t) => t > 0).sort((a, b) => a - b);
        const ttfbStat = tt.length
          ? h("span", { class: "chip accent" },
              "TTFB avg " + Math.round(tt.reduce((a, b) => a + b, 0) / tt.length) + "ms · p95 " + tt[Math.min(tt.length - 1, Math.floor(tt.length * 0.95))] + "ms")
          : null;
        const seg = h("div", { class: "seg" },
          ...[["all", "All"], ["errors", `Errors (${errs.length})`]].map(([id, label]) =>
            h("button", { class: recentFilter === id ? "on" : "", type: "button", onclick: () => { recentFilter = id; redraw(); } }, label)));
        return h("div", { class: "card" },
          h("div", { class: "card-title" },
            h("h3", null, "Recent requests"),
            h("div", { class: "side" },
              ttfbStat,
              ...Object.entries(byStatus).sort((a, b) => b[1] - a[1]).slice(0, 4).map(([st, cnt]) =>
                h("span", { class: "chip" + (Number(st) >= 500 || Number(st) === 0 ? " err" : "") }, st + " ×" + cnt)),
              seg)),
          !shown.length
            ? h("p", { class: "muted small", style: { margin: "0" } }, recent.length ? "No errors in recent requests." : "No requests yet.")
            : h("div", { class: "table-panel" }, h("table", { class: "table" },
                h("tr", null, h("th", null, "Time"), h("th", null, "Endpoint Key"), h("th", null, "Model"), h("th", { class: "num" }, "Status"), h("th", { class: "num" }, "Attempts"), h("th", { class: "num" }, "In"), h("th", { class: "num" }, "Out"), h("th", { class: "num" }, "TTFB")),
                ...shown.map((r) => h("tr", null,
                  h("td", { class: "muted small mono" }, new Date(r.time_ms).toLocaleTimeString()),
                  h("td", { style: { fontWeight: "500" } }, r.endpoint),
                  h("td", { class: "mono" }, r.model, r.estimated && h("span", { class: "muted small", title: "The upstream omitted one or more token counts" }, " · estimated usage")),
                  h("td", { class: "num" }, FG.badge(String(r.status), r.status > 0 && r.status < 400 ? "success" : r.status === 429 ? "warning" : "error", false)),
                  h("td", { class: "num mono" }, r.attempts),
                  h("td", { class: "num mono" }, FG.fmt(r.input_tokens)),
                  h("td", { class: "num mono" }, FG.fmt(r.output_tokens)),
                  h("td", { class: "num mono" }, r.ttfb_ms + "ms"))))));
      };

      const autoBtn = () =>
        h("button", {
          class: "btn sm" + (auto ? " primary" : " ghost"),
          type: "button",
          title: auto ? "Auto-refresh every 30s — click to pause" : "Auto-refresh paused — click to resume",
          onclick: () => { auto = !auto; FG._dashAuto = auto; applyAuto(); redraw(); },
        }, auto ? "Auto 30s" : "Paused");

      const applyAuto = () => {
        if (FG._dashTimer) { clearInterval(FG._dashTimer); FG._dashTimer = null; }
        if (auto) {
          FG._dashTimer = setInterval(() => { if (gen === FG.renderGen) load(); }, 30000);
        }
      };

      const redraw = () => {
        if (gen !== FG.renderGen) return;
        root.innerHTML = "";
        const stats = cache.stats || { minutes: [] };
        const totals = emptyBucket();
        let cost = 0;
        for (const m of stats.minutes || []) {
          addMinute(totals, m);
          cost += m.cost;
        }
        const { r: req, e: errs, i: inTok, o: outTok } = totals;
        const errRate = req > 0 ? (100 * errs / req) : 0;
        const perMin = req / rangeMin();
        root.append(
          h("div", { class: "dash-stack" },
            h("div", { class: "toolbar", style: { marginBottom: "0" } },
              h("div", { class: "seg" },
                ...["15m", "24h", "7d"].map((r) =>
                  h("button", { class: range === r ? "on" : "", type: "button", onclick: () => { range = r; load(); } }, r))),
              h("span", { class: "small faint mono", style: { marginRight: "auto" } },
                cache.updated ? "updated " + cache.updated : ""),
              autoBtn(),
              h("button", { class: "btn ghost sm", type: "button", onclick: () => load() }, FG.icons.refresh(), " Refresh")),
            tokenCard(totals),
            h("div", { class: "kpi-grid" },
              kpi("Requests", FG.fmt(req), (perMin >= 100 ? FG.fmt(Math.round(perMin)) : perMin.toFixed(1)) + "/min avg"),
              kpi("Failed", FG.fmt(errs), errs > 0 ? errRate.toFixed(errRate < 10 ? 1 : 0) + "% error rate" : "zero errors", errs > 0 ? "err" : ""),
              kpi("Success rate", req > 0 ? (100 - errRate).toFixed(errRate < 10 ? 1 : 0) + "%" : "—", req + " requests served", req > 0 && errRate < 5 ? "ok" : ""),
              kpi("Est. cost", FG.money(cost), inTok + outTok > 0 ? "$" + (cost / ((inTok + outTok) / 1e6)).toFixed(2) + " / 1M tok" : "no pricing set")),
            chartCard(),
            h("div", { class: "grid2" }, providerCard(), apiKeysCard()),
            upstreamCard(),
            modelsCard(),
            recentCard()));
      };

      let loadGen = 0;
      const load = async () => {
        const generation = ++loadGen;
        try {
          const [stats, health, recent] = await Promise.all([
            api.get("/stats?range=" + range),
            api.get("/health"),
            api.get("/recent"),
          ]);
          if (gen !== FG.renderGen || generation !== loadGen) return;
          cache.stats = stats;
          cache.health = health;
          cache.recent = recent;
          cache.updated = new Date().toLocaleTimeString();
        } catch (ex) {
          if (gen !== FG.renderGen || generation !== loadGen) return;
          root.innerHTML = "";
          root.append(h("div", { class: "card" },
            h("p", { class: "error-text", style: { margin: "0" } }, "Failed to load dashboard: " + ex.message)));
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
  const monogram = (name) =>
    h("div", { class: "pc-icon" }, (name || "?").charAt(0).toUpperCase());

  FG.pages.providers = {
    title: "Providers",
    sub: "Upstream providers in OpenAI or Anthropic format. Click a provider to manage keys and models.",
    async render(content) {
      const gen = FG.renderGen;
      const grid = h("div", { class: "provider-grid" });
      const toolbar = h("div", { class: "toolbar" });
      let allProviders = [];
      let query = "";

      const drawGrid = () => {
        grid.innerHTML = "";
        if (!allProviders.length) {
          toolbar.classList.add("hidden");
          grid.append(FG.empty("🔌", "Add your first provider",
            "Connect any OpenAI-compatible or Anthropic-compatible upstream to get started.",
            h("button", { class: "btn primary", type: "button", onclick: addModal }, FG.icons.plus(), " Add provider")));
          return;
        }
        toolbar.classList.remove("hidden");
        const q = query.trim().toLowerCase();
        const filtered = q
          ? allProviders.filter(({ provider: p }) =>
              p.name.toLowerCase().includes(q) ||
              p.base_url.toLowerCase().includes(q) ||
              p.protocol.toLowerCase().includes(q))
          : allProviders;

        if (!filtered.length) {
          grid.append(h("div", { class: "card", style: { gridColumn: "1/-1" } },
            FG.empty(null, "No matching providers", `No providers match "${query}".`)));
          return;
        }

        for (const { provider: p, keys } of filtered) {
          const active = keys.filter((k) => k.status === "active" && !(k.cooldown_remain_ms > 0)).length;
          const cooling = keys.filter((k) => k.status === "active" && k.cooldown_remain_ms > 0).length;
          const disabled = keys.filter((k) => k.status === "disabled").length;
          const toggle = h("button", {
            class: "btn ghost sm", type: "button",
            title: p.enabled ? "Disable provider" : "Enable provider",
            onclick: async (e) => {
              e.stopPropagation();
              const next = !p.enabled;
              toggle.disabled = true;
              try {
                await api.put("/providers/" + p.id, { ...p, enabled: next });
                p.enabled = next;
                FG.toast(p.enabled ? "Provider enabled" : "Provider disabled", "success");
                reload();
              } catch (ex) {
                toggle.disabled = false;
                FG.toast("Failed: " + ex.message, "error");
              }
            },
          }, p.enabled ? "Disable" : "Enable");
          const card = h("div", {
            class: "provider-card proto-" + (p.protocol === "anthropic" ? "anthropic" : "openai") + (p.enabled ? "" : " disabled"),
            onclick: () => { location.hash = "#/providers/" + p.id; },
          },
            h("div", { class: "pc-head" },
              monogram(p.name),
              h("div", { style: { minWidth: "0", flex: "1" } },
                h("div", { class: "pc-name" }, p.name),
                h("div", { class: "pc-url", title: p.base_url }, p.base_url)),
              FG.protocolChip(p.protocol)),
            h("div", { class: "pc-badges" },
              !p.enabled ? FG.badge("provider disabled", "warning") : null,
              FG.badge(active + " active", active ? "success" : "warning"),
              cooling ? FG.badge(cooling + " cooling", "warning") : null,
              disabled ? FG.badge(disabled + " disabled", "") : null),
            h("div", { class: "pc-foot" },
              h("span", { class: "small faint mono" },
                "keys: " + keys.length + (p.max_inflight > 0 ? ` · max ${p.max_inflight}` : "")),
              toggle));
          grid.append(card);
        }
      };

      const reload = async () => {
        grid.innerHTML = "";
        grid.append(h("div", { class: "loading-block", style: { "grid-column": "1/-1" } }, h("span", { class: "spinner" })));
        try {
          allProviders = (await api.get("/providers")) || [];
        } catch (ex) {
          if (gen !== FG.renderGen) return;
          grid.innerHTML = "";
          grid.append(h("div", { class: "card", style: { "grid-column": "1/-1" } },
            h("p", { class: "error-text", style: { margin: "0" } }, "Failed to load providers: " + ex.message)));
          return;
        }
        if (gen !== FG.renderGen) return;
        const totalKeys = allProviders.reduce((acc, x) => acc + (x.keys || []).length, 0);
        summaryEl.textContent = `${allProviders.length} provider${allProviders.length === 1 ? "" : "s"} · ${totalKeys} upstream key${totalKeys === 1 ? "" : "s"}`;
        drawGrid();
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
          }, h("div", { class: "s-name" }, FG.protocolChip(p), title),
            h("div", { class: "s-desc" }, desc));
          return c;
        };
        const save = h("button", { class: "btn primary", type: "button" }, "Create provider");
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
            FG.field("Protocol format", h("div", { class: "strategy-grid", style: { gridTemplateColumns: "1fr 1fr" } },
              fmtCard("openai", "OpenAI", "OpenAI-compatible /v1/chat/completions", "https://api.openai.com"),
              fmtCard("anthropic", "Anthropic", "Anthropic Messages API /v1/messages", "https://api.anthropic.com"))),
            FG.field("Name", name),
            FG.field("Base URL", url, "Root of the API, without /v1/chat/completions."),
            FG.field("Auth header override", auth, "Leave empty to use the protocol default (Authorization: Bearer / x-api-key)."),
            err),
          [h("button", { class: "btn ghost", type: "button", onclick: () => modal.close() }, "Cancel"), save]);
      };

      const searchInput = h("input", {
        class: "input compact", placeholder: "Filter providers…",
        oninput: (e) => { query = e.target.value; drawGrid(); },
      });
      const summaryEl = h("span", { class: "small muted mono", style: { marginLeft: "auto" } }, "");
      toolbar.append(searchInput, summaryEl);

      content.append(
        h("div", { class: "page-head" },
          h("div", null, h("h1", null, "Providers"), h("p", null, FG.pages.providers.sub)),
          h("div", { class: "page-actions" }, h("button", { class: "btn primary", type: "button", onclick: addModal }, FG.icons.plus(), " Add provider"))),
        toolbar,
        grid);
      await reload();
      if (gen !== FG.renderGen) return;
    },
  };

  /* ================= PROVIDER DETAIL ================= */
  const proxyAddressCell = (px) => {
    const cell = h("td", null, h("span", { class: "chip" }, px.scheme), " ",
      h("span", { class: "mono small" }, px.host));
    if (px.skip_tls_verify) {
      const badge = FG.badge("TLS skip", "warning", false);
      badge.title = "Certificate verification is disabled for this proxy (curl -k)";
      cell.append(" ", badge);
    }
    return cell;
  };

  FG.pages.providerDetail = {
    title: "Provider",
    async render(content, params) {
      const gen = FG.renderGen;
      const id = params[0];
      const root = h("div", { class: "dash-stack" });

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
            h("button", { class: "btn", type: "button", onclick: () => { location.hash = "#/providers"; } }, "Back to providers")));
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
        root.append(headCard(data), keysCard(data), await proxiesCard(data), await modelsCard(data));
      };

      /* ---- head ---- */
      const headCard = ({ provider: p, keys }) => {
        const toggleBtn = h("button", {
          class: "btn ghost sm", type: "button",
          onclick: async () => {
            toggleBtn.disabled = true;
            try {
              await api.put("/providers/" + p.id, { ...p, enabled: !p.enabled });
              FG.toast(!p.enabled ? "Provider enabled" : "Provider disabled", "success");
              load();
            } catch (ex) {
              toggleBtn.disabled = false;
              FG.toast("Update failed: " + ex.message, "error");
            }
          },
        }, p.enabled ? "Disable" : "Enable");
        const editBtn = h("button", { class: "btn sm", type: "button", onclick: () => editModal(p) }, FG.icons.edit(), " Edit");
        const delBtn = h("button", {
          class: "btn sm danger", type: "button", onclick: async () => {
            if (!(await FG.confirm("Delete provider", `Delete "${p.name}" and all its keys? Combos referencing its models will lose those steps.`, "Delete"))) return;
            await api.del("/providers/" + p.id);
            FG.toast("Provider deleted", "success");
            location.hash = "#/providers";
          },
        }, FG.icons.trash(), " Delete");
        const active = keys.filter((k) => k.status === "active" && !(k.cooldown_remain_ms > 0)).length;
        return h("div", { class: "card" },
          h("div", { style: { display: "flex", gap: "14px", alignItems: "center", flexWrap: "wrap" } },
            monogram(p.name),
            h("div", { style: { flex: "1", minWidth: "220px" } },
              h("div", { style: { display: "flex", gap: "8px", alignItems: "center", flexWrap: "wrap" } },
                h("h2", null, p.name),
                FG.protocolChip(p.protocol),
                p.enabled ? null : FG.badge("disabled", "warning"),
                p.max_inflight > 0 ? h("span", { class: "chip" }, `max ${p.max_inflight} inflight`) : null),
              h("div", { class: "mono small muted", style: { marginTop: "3px" } }, p.base_url),
              p.auth_header ? h("div", { class: "small faint mono", style: { marginTop: "2px" } }, "auth header: " + p.auth_header) : null),
            h("div", { style: { display: "flex", gap: "8px", alignItems: "center", flexWrap: "wrap" } },
              FG.badge(active + "/" + keys.length + " keys active", active ? "success" : "warning"),
              toggleBtn, editBtn, delBtn)));
      };

      const editModal = (p) => {
        const err = FG.formError();
        const name = h("input", { class: "input", value: p.name });
        const url = h("input", { class: "input mono", value: p.base_url });
        const concurrency = h("input", { class: "input", type: "number", min: "0", value: p.max_inflight || 0 });
        const auth = h("input", { class: "input mono", value: p.auth_header || "", placeholder: "empty = protocol default" });
        const save = h("button", { class: "btn primary", type: "button" }, "Save");
        save.addEventListener("click", async () => {
          err.hide();
          if (!name.value.trim() || !url.value.trim()) { err.show("Name and base URL are required."); return; }
          FG.withSpinner(save, true, "Saving…");
          try {
            const payload = {
              ...p,
              max_inflight: Math.max(0, Number(concurrency.value) || 0),
              name: name.value.trim(),
              base_url: url.value.trim(),
              auth_header: auth.value.trim(),
            };
            await api.put("/providers/" + p.id, payload);
            FG.toast("Provider updated", "success");
            modal.close();
            load();
          } catch (ex) {
            err.show(ex.message);
            FG.withSpinner(save, false);
          }
        });
        const modal = FG.modal("Edit provider — " + p.name,
          h("div", null,
            FG.field("Name", name),
            FG.field("Base URL", url),
            h("div", { class: "grid2" },
              FG.field("Concurrent requests", concurrency, "0 = unlimited"),
              FG.field("Auth header override", auth)),
            err),
          [h("button", { class: "btn ghost", type: "button", onclick: () => modal.close() }, "Cancel"), save]);
      };

      /* ---- keys ---- */
      const keysCard = ({ provider: p, keys }) => {
        const table = h("table", { class: "table" });
        const checkers = [];

        const editKeyModal = (k) => {
          const err = FG.formError();
          const weight = h("input", { class: "input", type: "number", min: "1", value: k.weight || 1 });
          const rpm = h("input", { class: "input", type: "number", min: "0", value: k.rpm_limit || 0 });
          const tpm = h("input", { class: "input", type: "number", min: "0", value: k.tpm_limit || 0 });
          const save = h("button", { class: "btn primary", type: "button" }, "Save");
          save.addEventListener("click", async () => {
            err.hide();
            FG.withSpinner(save, true, "Saving…");
            try {
              await api.put(`/providers/${p.id}/keys/${k.id}`, {
                weight: Math.max(1, parseInt(weight.value) || 1),
                rpm_limit: Math.max(0, parseInt(rpm.value) || 0),
                tpm_limit: Math.max(0, parseInt(tpm.value) || 0),
              });
              FG.toast("Key limits updated", "success");
              modal.close();
              load();
            } catch (ex) {
              err.show(ex.message);
              FG.withSpinner(save, false);
            }
          });
          const modal = FG.modal("Edit key #" + k.id + (k.name ? " — " + k.name : ""),
            h("div", null,
              h("div", { class: "grid3" },
                FG.field("Weight", weight, "Rotation weight"),
                FG.field("RPM limit", rpm, "0 = unlimited"),
                FG.field("TPM limit", tpm, "0 = unlimited")),
              err),
            [h("button", { class: "btn ghost", type: "button", onclick: () => modal.close() }, "Cancel"), save]);
        };

        const renderRows = () => {
          checkers.length = 0;
          table.innerHTML = "";
          table.append(h("tr", null,
            h("th", null, "Key"), h("th", null, "Label"), h("th", null, "Status"),
            h("th", { class: "num" }, "Weight"), h("th", { class: "num" }, "RPM"), h("th", { class: "num" }, "TPM"),
            h("th", { class: "num" }, "Calls"), h("th", { class: "num" }, "Errors"), h("th", null, "Last fail"),
            h("th", { style: { textAlign: "right" } }, "Actions")));
          if (!keys.length) {
            table.append(h("tr", null, h("td", { colspan: "10" },
              FG.empty("🔑", "No keys yet", "Add one key or paste a whole batch — one per line."))));
            return;
          }
          for (const k of keys) {
            const statusCell = h("td");
            if (k.status === "disabled") {
              const badge = FG.badge("disabled", "");
              if (k.disabled_reason) badge.title = k.disabled_reason;
              statusCell.append(badge);
            } else if (k.cooldown_remain_ms > 0) {
              const badge = FG.cooldownBadge();
              const reset = h("button", { class: "btn ghost sm", type: "button", onclick: async () => {
                reset.disabled = true;
                try {
                  await api.post(`/providers/${p.id}/keys/${k.id}/reset-cooldown`);
                  FG.toast("Cooldown reset", "success");
                  await load();
                } catch (ex) {
                  reset.disabled = false;
                  FG.toast("Failed to reset cooldown: " + ex.message, "error");
                }
              } }, "Reset cooldown");
              statusCell.append(badge, " ", reset);
              badge.update(k.cooldown_remain_ms, () => statusCell.replaceChildren(FG.badge("active", "success")));
            } else {
              statusCell.append(FG.badge("active", "success"));
            }

            const toggleBtn = h("button", {
              class: "btn ghost sm", type: "button",
              onclick: async () => {
                toggleBtn.disabled = true;
                try {
                  await api.put(`/providers/${p.id}/keys/${k.id}`, { status: k.status === "disabled" ? "active" : "disabled" });
                  FG.toast(k.status === "disabled" ? "Key enabled" : "Key disabled", "success");
                  load();
                } catch (ex) {
                  toggleBtn.disabled = false;
                  FG.toast("Failed: " + ex.message, "error");
                }
              },
            }, k.status === "disabled" ? "Enable" : "Disable");
            const kErr = k.errors || 0;
            const resEl = h("span", { style: { display: "inline-flex", verticalAlign: "middle", marginRight: "6px" } });
            const checkBtn = h("button", {
              class: "btn ghost sm", type: "button",
              title: "Verify this key against the provider with a lightweight /v1/models call",
            }, FG.icons.play(), " Check");
            const runCheck = async () => {
              FG.withSpinner(checkBtn, true, "Checking…");
              resEl.innerHTML = "";
              let ok = false;
              try {
                const r = await api.post(`/providers/${p.id}/keys/${k.id}/check`);
                ok = !!r.ok;
                const txt = ok
                  ? `✓ ${r.status} · ${r.latency_ms}ms` + (r.detail ? ` (${r.detail})` : "")
                  : `✗ ${r.status || "err"} · ${r.detail || "failed"}`;
                const b = FG.badge(txt, ok ? "success" : "error", false);
                b.classList.add("clip");
                b.title = txt;
                resEl.append(b);
              } catch (ex) {
                const b = FG.badge("✗ " + ex.message, "error", false);
                b.classList.add("clip");
                b.title = ex.message;
                resEl.append(b);
              }
              FG.withSpinner(checkBtn, false);
              return ok;
            };
            let inFlight = null;
            const check = () => {
              if (!inFlight) inFlight = runCheck().finally(() => { inFlight = null; });
              return inFlight;
            };
            checkBtn.addEventListener("click", check);
            checkers.push(check);
            table.append(h("tr", null,
              h("td", null, keyChip("key #" + k.id)),
              h("td", { class: "muted" }, k.name || "—"),
              statusCell,
              h("td", { class: "num mono" }, k.weight),
              h("td", { class: "num mono" }, k.rpm_limit || "∞"),
              h("td", { class: "num mono" }, k.tpm_limit || "∞"),
              h("td", { class: "num mono" }, FG.fmt(k.calls || 0)),
              h("td", { class: "num mono", style: { color: kErr ? "var(--error)" : null } }, FG.fmt(kErr)),
              h("td", { class: "small muted mono" }, k.last_err_ms > 0 ? (k.last_status || "") + " " + FG.timeAgo(k.last_err_ms) : "—"),
              h("td", { style: { textAlign: "right", whiteSpace: "nowrap" } },
                resEl,
                checkBtn, " ",
                h("button", { class: "btn ghost sm", type: "button", title: "Edit weight & limits", onclick: () => editKeyModal(k) }, FG.icons.edit()), " ",
                toggleBtn, " ",
                h("button", {
                  class: "btn sm danger", type: "button", title: "Delete key", onclick: async () => {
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
          const rpm = h("input", { class: "input", type: "number", value: "0", min: "0" });
          const tpm = h("input", { class: "input", type: "number", value: "0", min: "0" });
          const keyInput = h("input", { class: "input mono", placeholder: "sk-…", autocomplete: "off" });
          const bulk = h("textarea", { class: "textarea", placeholder: "one key per line\nsk-aaa…\nsk-bbb…" });
          const singleWrap = h("div", null, FG.field("API key", keyInput));
          const bulkWrap = h("div", null,
            FG.field("Keys", bulk, "One key per line. All keys share the label, weight, and rate limits below."));
          const tabs = h("div", { class: "form-row", style: { marginBottom: "14px" } },
            h("button", {
              class: "btn sm primary", type: "button", onclick: () => { mode = "bulk"; swap(); },
            }, "Bulk import"),
            h("button", {
              class: "btn sm", type: "button", onclick: () => { mode = "single"; swap(); },
            }, "Single key"));
          const swap = () => {
            tabs.querySelectorAll("button").forEach((b) => b.classList.toggle("primary", false));
            tabs.children[mode === "bulk" ? 0 : 1].classList.add("primary");
            singleWrap.classList.toggle("hidden", mode !== "single");
            bulkWrap.classList.toggle("hidden", mode !== "bulk");
          };
          swap();
          const save = h("button", { class: "btn primary", type: "button" }, "Add keys");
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
              await api.post(`/providers/${p.id}/keys`, {
                keys: list,
                name: label.value.trim(),
                weight: parseInt(weight.value) || 1,
                rpm_limit: parseInt(rpm.value) || 0,
                tpm_limit: parseInt(tpm.value) || 0,
              });
              FG.toast(list.length + " key(s) added", "success");
              modal.close();
              load();
            } catch (ex) { err.show(ex.message); FG.withSpinner(save, false); }
          });
          const modal = FG.modal("Add API keys — " + p.name,
            h("div", null, tabs, singleWrap, bulkWrap,
              h("div", { class: "grid2" }, FG.field("Label", label), FG.field("Weight", weight)),
              h("div", { class: "grid2" }, FG.field("RPM limit", rpm, "0 = unlimited"), FG.field("TPM limit", tpm, "0 = unlimited")),
              err),
            [h("button", { class: "btn ghost", type: "button", onclick: () => modal.close() }, "Cancel"), save]);
        };

        const checkAllBtn = h("button", {
          class: "btn sm", type: "button", title: "Verify every key against the provider",
          onclick: async () => {
            if (!checkers.length) return;
            const total = checkers.length;
            const queue = checkers.values();
            let ok = 0, done = 0;
            FG.withSpinner(checkAllBtn, true, `Checking 0/${total}…`);
            const worker = async () => {
              for (const check of queue) {
                if (gen !== FG.renderGen || !table.isConnected) return;
                if (await check()) ok++;
                done++;
                FG.withSpinner(checkAllBtn, true, `Checking ${done}/${total}…`);
              }
            };
            try {
              const parallel = Math.min(total, 4, p.max_inflight > 0 ? p.max_inflight : 4);
              await Promise.all(Array.from({ length: parallel }, worker));
              if (gen === FG.renderGen && table.isConnected) {
                FG.toast(`${ok}/${total} keys valid`, ok === total ? "success" : "error");
              }
            } finally {
              FG.withSpinner(checkAllBtn, false);
            }
          },
        }, FG.icons.play(), " Check all");
        return h("div", { class: "card" },
          h("div", { class: "card-title" },
            h("h3", null, "API keys ", h("span", { class: "faint mono" }, "(" + keys.length + ")")),
            h("div", { class: "side" },
              keys.length ? checkAllBtn : null,
              h("button", { class: "btn sm primary", type: "button", onclick: addModal }, FG.icons.plus(), " Add keys"))),
          h("div", { class: "table-panel" }, table));
      };

      const keyChip = (text) => {
        const chip = h("button", { class: "chip", type: "button", style: { cursor: "pointer" }, title: "Click to copy key reference" },
          FG.icons.lock(), " ", text);
        chip.addEventListener("click", () => FG.copy(text, chip));
        return chip;
      };

      /* ---- egress proxies ---- */
      const proxiesCard = async ({ provider: p }) => {
        const card = h("div", { class: "card" });
        let proxies = [];
        try { proxies = (await api.get("/proxies")) || []; } catch (_) { proxies = []; }
        const byID = new Map(proxies.map((x) => [x.id, x]));
        const pool = () => (p.proxy_ids || []).map((id) => byID.get(id)).filter(Boolean);
        const assigned = new Set(p.proxy_ids || []);
        const available = proxies.filter((px) => px.enabled && !assigned.has(px.id));

        const addProxies = () => {
          const selected = new Set();
          const boxes = new Map();
          const err = FG.formError();
          const add = h("button", { class: "btn primary", type: "button", disabled: true }, "Add selected");
          const all = FG.headCheck(available, selected, () => {
            for (const [id, box] of boxes) box.checked = selected.has(id);
            sync();
          });
          const sync = () => {
            all.sync();
            add.disabled = !selected.size;
            add.textContent = selected.size ? `Add selected (${selected.size})` : "Add selected";
          };
          const choices = h("fieldset", { class: "proxy-picker" },
            h("label", { class: "key-pick" }, all, `Select all (${available.length})`),
            h("div", { class: "key-picks" }, available.map((px) => {
              const box = FG.rowCheck(selected, px.id, sync);
              boxes.set(px.id, box);
              return h("label", { class: "key-pick" }, box, px.name,
                h("span", { class: "mono small muted" }, px.scheme + " " + px.host));
            })));
          const modal = FG.modal("Add proxies — " + p.name, h("div", null, choices, err),
            [h("button", { class: "btn ghost", type: "button", onclick: () => modal.close() }, "Cancel"), add]);
          add.addEventListener("click", async () => {
            choices.disabled = true;
            FG.withSpinner(add, true, "Adding…");
            err.hide();
            try {
              const ids = available.filter((px) => selected.has(px.id)).map((px) => px.id);
              await api.post(`/providers/${p.id}/proxies`, { proxy_ids: ids });
              modal.close();
              FG.toast("Egress pool updated", "success");
              await load();
            } catch (ex) {
              err.show(ex.message);
              choices.disabled = false;
              FG.withSpinner(add, false);
            }
          });
          all.focus();
        };

        const removeAll = async (event) => {
          const button = event.currentTarget;
          const count = assigned.size;
          const members = count === 1 ? "1 proxy" : `all ${count} proxies`;
          if (!(await FG.confirm("Remove all proxies from provider",
            `Remove ${members} from "${p.name}"? New requests to this provider will connect directly from the gateway.`,
            "Remove all"))) return;
          FG.withSpinner(button, true, "Removing…");
          try {
            await api.del(`/providers/${p.id}/proxies`);
            FG.toast("All proxies removed from " + p.name, "success");
            await load();
          } catch (ex) {
            FG.toast("Could not clear the proxy pool: " + ex.message, "error");
            FG.withSpinner(button, false);
          }
        };

        const savePool = async (ids) => {
          try {
            await api.put("/providers/" + p.id, { ...p, proxy_ids: ids });
            FG.toast("Egress pool updated", "success");
          } catch (ex) {
            FG.toast("Update failed: " + ex.message, "error");
          }
          load();
        };

        const render = () => {
          card.innerHTML = "";
          const rows = pool();
          card.append(
            h("div", { class: "card-title" },
              h("h3", null, "Egress proxy pool"),
              h("div", { class: "side" },
                assigned.size ? h("button", { class: "btn sm danger", type: "button",
                  title: "Remove every proxy from this provider", onclick: removeAll }, FG.icons.x(), " Remove all") : null,
                proxies.length ? h("button", { class: "btn sm", type: "button", disabled: !available.length,
                    title: available.length ? "Choose proxies to append to this pool" : "No more enabled proxies to add",
                    onclick: addProxies }, FG.icons.plus(), " Add proxies")
                  : h("a", { class: "btn ghost sm", href: "#/proxies" }, FG.icons.plus(), " Create proxy"))),
            rows.length ? h("table", { class: "table" },
              h("tr", null, h("th", { class: "num" }, "#"), h("th", null, "Proxy"), h("th", null, "Address"),
                h("th", { class: "num" }, "Calls"), h("th", null, "Status"), h("th", { style: { textAlign: "right" } }, "")),
              ...rows.map((px, i) => {
                const ids = p.proxy_ids || [];
                const move = (dir) => {
                  const next = [...ids];
                  const j = i + dir;
                  if (j < 0 || j >= next.length) return;
                  [next[i], next[j]] = [next[j], next[i]];
                  savePool(next);
                };
                let statusEl;
                if (!px.enabled) statusEl = FG.badge("disabled", "");
                else if (px.cooldown_remain_ms > 0) { statusEl = FG.cooldownBadge(); statusEl.update(px.cooldown_remain_ms); }
                else statusEl = FG.badge("active", "success");
                return h("tr", null,
                  h("td", { class: "num mono" }, i + 1),
                  h("td", { style: { fontWeight: "600" } }, px.name),
                  proxyAddressCell(px),
                  h("td", { class: "num small mono" }, FG.fmt(px.calls || 0)),
                  h("td", null, statusEl),
                  h("td", { style: { textAlign: "right", whiteSpace: "nowrap" } },
                    h("button", { class: "btn ghost sm", type: "button", title: "Move up", onclick: () => move(-1) }, FG.icons.arrowUp()), " ",
                    h("button", { class: "btn ghost sm", type: "button", title: "Move down", onclick: () => move(1) }, FG.icons.arrowDown()), " ",
                    h("button", { class: "btn sm danger", type: "button", title: "Remove from pool",
                      onclick: () => savePool(ids.filter((x) => x !== px.id)) }, FG.icons.x())));
              }))
              : p.proxy_pool_blocked ? h("div", { class: "toolbar" },
                h("span", { class: "small" }, "Connections blocked. Auto-delete removed the last proxy. Add a proxy or allow direct connections."),
                h("button", { class: "btn sm", type: "button", onclick: async (event) => {
                  const button = event.currentTarget;
                  FG.withSpinner(button, true, "Saving…");
                  try {
                    await api.post(`/providers/${p.id}/direct`);
                    FG.toast("Direct connections enabled for " + p.name, "success");
                    await load();
                  } catch (ex) {
                    FG.toast(ex.message, "error");
                    FG.withSpinner(button, false);
                  }
                } }, "Use direct connection"))
              : h("p", { class: "small muted", style: { margin: "6px 0 2px" } },
                "Direct egress: upstream requests leave from this host's own address. Add proxies to route them through a pool."));
        };
        render();
        return card;
      };

      /* ---- models ---- */
      const modelsCard = async ({ provider: p }) => {
        const table = h("table", { class: "table" });
        let models = await api.get(`/providers/${p.id}/models`);
        let filter = "";

        const tokenFields = (m = {}) => {
          const input = (label, value) => h("input", {
            class: "input mono", type: "number", step: 1, min: 1, max: 2147483647,
            value: value || "", placeholder: "Automatic", "aria-label": label,
          });
          const context = input("Context window", m.context_window);
          const output = input("Max output tokens", m.max_output_tokens);
          const hint = (n) => n ? `Provider reports ${n.toLocaleString()} tokens` : "No provider limit reported";
          const form = h("div", { class: "grid2" },
            FG.field("Context window", context, hint(m.provider_limits?.context_window)),
            FG.field("Max output tokens", output, hint(m.provider_limits?.max_output_tokens)));
          const read = () => {
            if (!context.reportValidity() || !output.reportValidity()) return;
            return { context_window: context.valueAsNumber || 0, max_output_tokens: output.valueAsNumber || 0 };
          };
          return { form, read };
        };

        const limitButton = (m) => {
          const button = h("button", { class: "model-limits", type: "button",
            "aria-label": "Edit token limits for " + m.name });
          const show = () => {
            const context = m.context_window || m.provider_limits.context_window;
            let output = m.max_output_tokens || m.provider_limits.max_output_tokens;
            if (context && output) output = Math.min(output, context);
            const fmt = (n) => n ? n.toLocaleString() : "—";
            const label = context || output ? `Context ${fmt(context)} · Output ${fmt(output)}` : "Set token limits";
            button.replaceChildren(label, FG.icons.edit());
            button.title = m.context_window || m.max_output_tokens ? "Edit token overrides" : "Edit token limits";
          };
          show();
          button.addEventListener("click", () => {
            const err = FG.formError();
            const limits = tokenFields(m);
            const save = h("button", { class: "btn primary", type: "button" }, "Save limits");
            const modal = FG.modal("Token limits",
              h("div", null,
                h("div", { class: "mono", style: { marginBottom: "14px", overflowWrap: "anywhere" } }, m.name),
                limits.form,
                h("p", { class: "small muted" }, "Leave a field blank to follow the provider. Values you enter stay in effect after each fetch. Output is capped at the context window."), err),
              [h("button", { class: "btn ghost", type: "button", onclick: () => modal.close() }, "Cancel"), save]);
            save.addEventListener("click", async () => {
              err.hide();
              const body = limits.read();
              if (!body) return;
              FG.withSpinner(save, true, "Saving…");
              try {
                Object.assign(m, await api.put(`/models/${m.id}/limits`, body));
                show();
                modal.close();
                FG.toast("Token limits saved for " + m.name, "success");
              } catch (ex) { err.show(ex.message); FG.withSpinner(save, false); }
            });
          });
          return button;
        };

        const renderRows = () => {
          table.innerHTML = "";
          table.append(h("tr", null,
            h("th", null, "Model ID"),
            h("th", { class: "num" }, "$ / 1M in"), h("th", { class: "num" }, "$ / 1M out"),
            h("th", { class: "num" }, "$ / 1M cache read"), h("th", { class: "num" }, "$ / 1M cache write"),
            h("th", null, "Source"), h("th", { style: { textAlign: "right" } }, "Actions")));
          const q = filter.trim().toLowerCase();
          const shown = q ? models.filter((m) => m.name.toLowerCase().includes(q)) : models;
          if (!shown.length) {
            table.append(h("tr", null, h("td", { colspan: "7" },
              models.length
                ? FG.empty(null, "No matching models", `No models match "${filter}".`)
                : FG.empty("📦", "No models for this provider", "Fetch the list from the provider, or add one manually."))));
            return;
          }
          for (const m of shown) {
            const priceInput = (value, label, optional = false) => h("input", {
              class: "input compact mono", style: { width: "86px", textAlign: "right" },
              type: "number", step: "any", min: "0", value, "aria-label": label + " price for " + m.name,
              placeholder: optional ? "Input rate" : null,
            });
            const inPrice = priceInput(m.input_price, "Input");
            const outPrice = priceInput(m.output_price, "Output");
            const readPrice = priceInput(m.cache_read_price, "Cache read", true);
            const writePrice = priceInput(m.cache_write_price, "Cache write", true);
            const fields = [inPrice, outPrice, readPrice, writePrice];
            const savePrice = async () => {
              if (!fields.every((el) => el.reportValidity())) return;
              const body = { provider_id: m.provider_id, name: m.name, enabled: m.enabled,
                input_price: inPrice.valueAsNumber || 0, output_price: outPrice.valueAsNumber || 0,
                cache_read_price: readPrice.value === "" ? null : readPrice.valueAsNumber,
                cache_write_price: writePrice.value === "" ? null : writePrice.valueAsNumber };
              try {
                await api.put("/models/" + m.id, body);
                Object.assign(m, body);
                FG.toast("Price saved for " + m.name, "success");
              } catch (ex) {
                FG.toast("Save failed: " + ex.message, "error");
              }
            };
            fields.forEach((el) => el.addEventListener("change", savePrice));
            const source = h("td");
            const toggleSource = h("button", { class: "btn sm", type: "button" });
            const showSource = () => {
              const manual = m.source === "manual";
              const badge = FG.badge(m.source, manual ? "success" : "info", false);
              if (manual) {
                badge.prepend(FG.icons.lock());
                badge.title = "Kept on every fetch, even when the provider omits this model.";
              }
              source.replaceChildren(badge);
              toggleSource.textContent = manual ? "Use provider list" : "Mark manual";
              toggleSource.title = manual ? "Allow future fetches to remove this model" : "Keep this model on every fetch";
            };
            showSource();
            toggleSource.addEventListener("click", async () => {
              const manual = m.source === "manual";
              if (manual && !(await FG.confirm("Use provider list?",
                `If the provider omits "${m.name}" on a future fetch, the gateway will delete it and its combo steps.`,
                "Use provider list"))) return;
              FG.withSpinner(toggleSource, true, "Saving…");
              try {
                const r = await api.put(`/models/${m.id}/source`, { source: manual ? "fetched" : "manual" });
                m.source = r.source;
                FG.toast(manual ? `${m.name} now follows the provider list` : `${m.name} will be kept on every fetch`, "success");
              } catch (ex) {
                FG.toast("Update failed: " + ex.message, "error");
              } finally {
                FG.withSpinner(toggleSource, false);
                showSource();
              }
            });
            table.append(h("tr", null,
              h("td", { class: "mono", style: { fontWeight: "600" } }, m.name,
                m.image_input ? [" ", FG.badge("Image input", "info", false)] : null,
                limitButton(m)),
              ...fields.map((el) => h("td", { class: "num" }, el)),
              source,
              h("td", { style: { textAlign: "right", whiteSpace: "nowrap" } },
                toggleSource, " ",
                h("button", {
                  class: "btn sm danger", type: "button", title: "Delete model", onclick: async () => {
                    if (!(await FG.confirm("Delete model", `Delete "${m.name}"? Combos using it will drop this step.`, "Delete"))) return;
                    await api.del("/models/" + m.id);
                    FG.toast("Model deleted", "success");
                    load();
                  },
                }, FG.icons.trash()))));
          }
        };

        const refreshBtn = h("button", {
          class: "btn sm", type: "button",
          title: "Update token limits and input types for matching models without adding or deleting models or combo steps.",
          onclick: async () => {
            fetchBtn.disabled = true;
            FG.withSpinner(refreshBtn, true, "Refreshing…");
            try {
              const r = await api.post(`/providers/${p.id}/models/refresh`);
              models = await api.get(`/providers/${p.id}/models`);
              renderRows();
              FG.toast(`${r.matched} matched · ${r.updated} updated · ${models.length - r.matched} missing upstream`, "success");
            } catch (ex) {
              FG.toast("Refresh failed: " + ex.message, "error");
            } finally {
              fetchBtn.disabled = false;
              FG.withSpinner(refreshBtn, false);
            }
          },
        }, FG.icons.refresh(), " Refresh metadata");

        const fetchModels = async (allowEmpty = false) => {
          refreshBtn.disabled = true;
          FG.withSpinner(fetchBtn, true, "Fetching…");
          try {
            const r = await api.post(`/providers/${p.id}/models/fetch${allowEmpty ? "?allow_empty=true" : ""}`);
            const steps = r.removed_steps ? ` · ${r.removed_steps} combo step${r.removed_steps === 1 ? "" : "s"} removed` : "";
            const total = r.total + r.manual_kept;
            const kept = r.manual_kept ? ` · ${r.manual_kept} manual kept` : "";
            const updated = r.updated ? ` · metadata updated for ${r.updated}` : "";
            FG.toast(`${total} model${total === 1 ? "" : "s"} · ${r.created} added · ${r.deleted} removed${updated}${kept}${steps}`, "success");
            await load();
          } catch (ex) {
            refreshBtn.disabled = false;
            FG.withSpinner(fetchBtn, false);
            if (ex.status === 412 && !allowEmpty) {
              if (await FG.confirm("Empty model list",
                `${p.name} returned no models. Fetch again and remove all fetched models and their combo steps if the list is still empty? Manual models will stay.`,
                "Fetch again")) await fetchModels(true);
              return;
            }
            FG.toast("Fetch failed: " + ex.message, "error");
          }
        };
        const fetchBtn = h("button", {
          class: "btn sm primary", type: "button", onclick: async () => {
            if (models.some((m) => m.source === "fetched") && !(await FG.confirm(`Sync models for ${p.name}?`,
              "The first available API key determines the list. Fetched models missing from it will be deleted along with their combo steps. Manual models will stay.",
              "Sync models"))) return;
            await fetchModels();
          },
        }, FG.icons.refresh(), " Fetch models");

        const addModal = () => {
          const err = FG.formError();
          const name = h("input", { class: "input mono", placeholder: "the model id this provider expects" });
          const limits = tokenFields();
          const save = h("button", { class: "btn primary", type: "button" }, "Add model");
          save.addEventListener("click", async () => {
            err.hide();
            if (!name.value.trim()) { err.show("Model name is required."); return; }
            const overrides = limits.read();
            if (!overrides) return;
            FG.withSpinner(save, true, "Adding…");
            try {
              await api.post("/models", { name: name.value.trim(), provider_id: p.id, enabled: true, ...overrides });
              FG.toast("Model added", "success");
              modal.close();
              load();
            } catch (ex) { err.show(ex.message); FG.withSpinner(save, false); }
          });
          const modal = FG.modal("Add model — " + p.name,
            h("div", null,
              FG.field("Model name", name, "Enter the upstream model ID. Manual models stay in the catalog on every fetch."),
              limits.form, err),
            [h("button", { class: "btn ghost", type: "button", onclick: () => modal.close() }, "Cancel"), save]);
        };
        renderRows();

        const searchEl = models.length > 5
          ? h("input", {
              class: "input compact", style: { width: "200px" }, placeholder: "Filter models…",
              oninput: (e) => { filter = e.target.value; renderRows(); },
            })
          : null;

        return h("div", { class: "card" },
          h("div", { class: "card-title" },
            h("h3", null, "Models", h("span", { class: "faint mono" }, " (" + models.length + ")")),
            h("div", { class: "side" },
              searchEl,
              models.length ? refreshBtn : null,
              fetchBtn,
              h("button", { class: "btn sm", type: "button", onclick: addModal }, FG.icons.plus(), " Add model"))),
          h("div", { class: "table-panel" }, table));
      };

      await load();
      if (gen !== FG.renderGen) return;
      content.append(
        h("a", { class: "backlink", href: "#/providers" }, "← Back to Providers"),
        root);
    },
  };

  /* ================= EGRESS PROXIES ================= */
  FG.pages.proxies = {
    title: "Proxies",
    sub: "Named HTTP/HTTPS/SOCKS5 egress proxies. Assign one or more to a provider and its upstream requests go through the pool, rotating round-robin. Test every tunnel, purge the faulty ones, and delete in bulk.",
    async render(content) {
      const gen = FG.renderGen;
      let allProxies = [];
      const selected = new Set();  // proxy ids checked in the table
      const testResults = new Map(); // proxy id -> last tunnel-check verdict
      let testRun = null;           // controller and progress for the current batch
      let query = "";
      let statusFilter = "all";
      let sortMode = "added";      // added | name | errors | calls
      let loadVersion = 0;
      let headBox = null;
      const rowRefs = new Map();    // visible rows, for live check and selection updates

      const autoDeleteSettings = async (event) => {
        const opener = event.currentTarget;
        FG.withSpinner(opener, true, "Loading…");
        let rule;
        try {
          rule = await api.get("/proxies/auto-delete");
        } catch (ex) {
          FG.toast(ex.message, "error");
          return;
        } finally {
          FG.withSpinner(opener, false);
        }
        if (gen !== FG.renderGen) return;
        const enabled = h("input", { type: "checkbox", checked: rule.enabled });
        const percent = h("input", { id: "proxy-min-success", class: "input", type: "number", min: 0, max: 100,
          step: 1, required: true, value: rule.min_success_percent });
        const err = FG.formError();
        const save = h("button", { class: "btn primary", type: "button" }, "Save");
        const modal = FG.modal("Automatic proxy deletion",
          h("div", null,
            h("label", { class: "key-pick" }, enabled, "Enable automatic deletion"),
            h("div", { class: "field" }, h("label", { for: percent.id }, "Minimum connection success (%)"), percent,
              h("div", { class: "hint" }, "Every minute, delete proxies with more than 100 routed calls and a success rate below this value. Counts start at gateway startup or when the proxy connection settings change.")),
            h("p", { class: "small muted" }, "An upstream HTTP response counts as a successful connection. Manual checks are excluded. A provider that loses its last proxy will block connections."), err),
          [h("button", { class: "btn ghost", type: "button", onclick: () => modal.close() }, "Cancel"), save]);
        save.addEventListener("click", async () => {
          if (!percent.reportValidity()) return;
          FG.withSpinner(save, true, "Saving…");
          err.hide();
          try {
            await api.put("/proxies/auto-delete", { enabled: enabled.checked, min_success_percent: percent.valueAsNumber });
            modal.close();
            FG.toast("Auto-delete settings saved", "success");
            await load();
          } catch (ex) {
            err.show(ex.message);
            FG.withSpinner(save, false);
          }
        });
      };

      const proxyModal = (existing) => {
        const isEdit = !!existing;
        const err = FG.formError();
        const name = h("input", { class: "input", placeholder: "e.g. eu-egress, tor-exit-2", value: existing ? existing.name : "" });
        const url = h("input", { class: "input mono", placeholder: "socks5://user:pass@host:1080",
          value: "", autocomplete: "off" });
        const skipTLS = h("input", { type: "checkbox", checked: existing ? !!existing.skip_tls_verify : false });
        const enabled = h("input", { type: "checkbox", checked: existing ? existing.enabled : true });
        const save = h("button", { class: "btn primary", type: "button" }, isEdit ? "Save changes" : "Create proxy");
        save.addEventListener("click", async () => {
          err.hide();
          if (!name.value.trim()) { err.show("Name is required."); return; }
          if (!isEdit && !url.value.trim()) { err.show("Proxy URL is required."); return; }
          if (!isEdit && !/^(https?|socks5h?):\/\//i.test(url.value.trim())) {
            err.show("URL must start with http://, https://, socks5://, or socks5h://.");
            return;
          }
          FG.withSpinner(save, true, isEdit ? "Saving…" : "Creating…");
          const payload = { name: name.value.trim(), enabled: enabled.checked, skip_tls_verify: skipTLS.checked };
          if (url.value.trim()) payload.url = url.value.trim();
          try {
            if (isEdit) await api.put("/proxies/" + existing.id, payload);
            else await api.post("/proxies", payload);
            FG.toast(isEdit ? "Proxy updated" : "Proxy created", "success");
            modal.close();
            load();
          } catch (ex) { err.show(ex.message); FG.withSpinner(save, false); }
        });
        const modal = FG.modal(isEdit ? "Edit proxy — " + existing.name : "Create egress proxy",
          h("div", null,
            FG.field("Name", name),
            FG.field("Proxy URL", url, isEdit
              ? "Leave empty to keep the stored URL (credentials are not shown). Supported: http, https, socks5, socks5h."
              : "Full URL with optional credentials. Example: socks5://user:pass@10.0.0.5:1080"),
            FG.field("Skip TLS verification",
              h("label", { style: { display: "flex", gap: "8px", alignItems: "center" } },
                skipTLS,
                h("span", { class: "small muted" }, "accept the proxy's certificates (curl -k)")),
              "For proxies that intercept TLS and re-present the target with their own certificate. The proxy sees provider traffic and API keys in cleartext — only enable for proxies you control."),
            FG.field("Enabled", h("label", { style: { display: "flex", gap: "8px", alignItems: "center" } }, enabled, h("span", { class: "small muted" }, "route traffic through this proxy"))),
            err),
          [h("button", { class: "btn ghost", type: "button", onclick: () => modal.close() }, "Cancel"), save]);
      };

      const importModal = () => {
        const err = FG.formError();
        const report = h("div");
        const text = h("textarea", { class: "textarea mono", style: { minHeight: "170px" }, placeholder:
          "http://host:8080\nhttps://host:443\nsocks5://host:1080\nsocks4://host:1080\nsocks5://user:pass@host:1080" });
        const skipTLS = h("input", { type: "checkbox" });
        const submit = h("button", { class: "btn primary", type: "button" }, FG.icons.plus(), " Import");
        const done = h("button", { class: "btn", type: "button", onclick: () => { modal.close(); load(); } }, "Done");
        done.style.display = "none";
        submit.addEventListener("click", async () => {
          err.hide();
          report.innerHTML = "";
          const lines = text.value.split("\n").filter((l) => l.trim());
          if (!lines.length) { err.show("Paste at least one proxy URL."); return; }
          FG.withSpinner(submit, true, "Importing…");
          try {
            const r = await api.post("/proxies/bulk", { urls: text.value, skip_tls_verify: skipTLS.checked });
            const created = r.created || [];
            const dups = r.duplicates || [];
            const failed = r.failed || [];
            FG.toast(`Imported ${created.length}` + (dups.length ? ` · ${dups.length} duplicate${dups.length > 1 ? "s" : ""}` : ""), "success");
            if (!failed.length && !dups.length) {
              modal.close();
              load();
              return;
            }
            // keep the modal open with a per-line report when anything
            // needs attention
            submit.style.display = "none";
            done.style.display = "";
            const items = [];
            for (const f of failed) items.push(h("li", null,
              h("span", { class: "mono small" }, `line ${f.line}: ${f.url}`),
              h("span", { class: "small", style: { color: "var(--error)" } }, " — " + f.error)));
            for (const d of dups) items.push(h("li", null,
              h("span", { class: "mono small" }, d),
              h("span", { class: "small muted" }, " — already exists, skipped")));
            report.append(
              h("p", { class: "small muted" },
                `Created ${created.length} · duplicates ${dups.length} · failed ${failed.length}`),
              h("ul", { class: "small", style: { paddingLeft: "18px", display: "grid", gap: "4px" } }, ...items));
          } catch (ex) {
            err.show(ex.message);
            FG.withSpinner(submit, false);
          }
        });
        const modal = FG.modal("Import proxy list",
          h("div", null,
            FG.field("Proxy URLs", text, "One proxy per line — http, https, socks5, socks5h, socks4, socks4a. Existing proxies are skipped; invalid lines are reported with their line number."),
            FG.field("Skip TLS verification",
              h("label", { style: { display: "flex", gap: "8px", alignItems: "center" } },
                skipTLS,
                h("span", { class: "small muted" }, "accept the proxies' certificates (curl -k) — applies to every imported proxy"))),
            err, report),
          [h("button", { class: "btn ghost", type: "button", onclick: () => modal.close() }, "Cancel"), submit, done]);
        text.focus();
      };

      /* ---- filtering & sorting ---- */
      const statusOf = (px) => {
        if (!px.enabled) return "disabled";
        if (px.cooldown_remain_ms > 0) return "cooling";
        return testResults.get(px.id)?.ok === false ? "failed" : "active";
      };

      const shownRows = () => {
        const q = query.trim().toLowerCase();
        const rows = allProxies.filter((px) => {
          if (statusFilter === "unassigned") {
            if ((px.used_by || []).length) return false;
          } else if (statusFilter === "failed") {
            if (testResults.get(px.id)?.ok !== false) return false;
          } else if (statusFilter !== "all" && statusOf(px) !== statusFilter) {
            return false;
          }
          if (!q) return true;
          return px.name.toLowerCase().includes(q)
            || px.host.toLowerCase().includes(q)
            || px.scheme.toLowerCase().includes(q)
            || (px.used_by || []).some((n) => n.toLowerCase().includes(q));
        });
        switch (sortMode) {
          case "name": return [...rows].sort((a, b) => a.name.localeCompare(b.name));
          case "errors": return [...rows].sort((a, b) => (b.errors - a.errors) || (b.calls - a.calls) || (a.id - b.id));
          case "calls": return [...rows].sort((a, b) => (b.calls - a.calls) || (a.id - b.id));
          default: return [...rows].sort((a, b) => a.id - b.id);
        }
      };

      /* ---- tunnel checks: one row, or a bounded-parallel batch ---- */
      const targetInput = h("input", {
        id: "proxy-check-target", class: "input compact mono", type: "url",
        placeholder: "https://api.openai.com/v1/models", pattern: "[Hh][Tt][Tt][Pp][Ss]?://.+",
        title: "Enter an HTTP or HTTPS URL", autocomplete: "off",
        oninput: () => { if (testResults.size) clearResults(); },
      });
      const checkTarget = () => targetInput.value.trim() || targetInput.placeholder;
      const resultBadge = (r) => {
        const txt = r.ok
          ? `✓ ${r.status || "tunnel ok"} · ${r.latency_ms}ms`
          : `✗ ${r.detail || "failed"}`;
        const b = FG.badge(txt, r.ok ? "success" : "error", false);
        b.classList.add("clip");
        b.title = txt;
        return b;
      };

      const clearResults = () => {
        testResults.clear();
        renderTable();
        syncStrip();
      };

      const showResult = (id, r) => {
        testResults.set(id, r);
        if (statusFilter === "active" || statusFilter === "failed") {
          renderTable();
        } else {
          const ref = rowRefs.get(id);
          if (ref) paintStatus(ref.px, ref.statusCell);
        }
        syncStrip();
      };

      const checkOne = async (px, btn) => {
        if (!targetInput.reportValidity()) return;
        FG.withSpinner(btn, true, "Checking…");
        try {
          const target = checkTarget();
          const r = await api.post(`/proxies/${px.id}/check`, { url: target });
          if (target === checkTarget()) showResult(px.id, r);
        } catch (ex) {
          FG.toast(ex.message, "error");
        } finally {
          FG.withSpinner(btn, false);
        }
      };

      const runChecks = async (ids) => {
        if (testRun) { testRun.controller.abort(); return; }
        if (!ids.length || !targetInput.reportValidity()) return;
        const controller = new AbortController();
        const cancel = () => controller.abort();
        window.addEventListener("hashchange", cancel, { once: true });
        testRun = { controller, done: 0, total: ids.length };
        targetInput.disabled = true;
        for (const id of ids) testResults.delete(id);
        renderTable();
        syncStrip();
        try {
          await api.postLines("/proxies/bulk-check", { ids, url: checkTarget() }, controller.signal, (r) => {
            testRun.done++;
            showResult(r.id, r);
            syncTestAllBtn();
          });
          if (testRun.done !== testRun.total && !controller.signal.aborted) {
            FG.toast("Proxy check ended before all results arrived.", "error");
          }
        } catch (ex) {
          if (!controller.signal.aborted) FG.toast(ex.message, "error");
        } finally {
          window.removeEventListener("hashchange", cancel);
          controller.abort();
          testRun = null;
          targetInput.disabled = false;
          renderTable();
          syncStrip();
        }
      };

      /* ---- bulk deletion (selection, purge-failed, clear-all) ---- */
      const bulkDelete = async (ids, title, message, actionLabel, doneToast) => {
        if (!(await FG.confirm(title, message, actionLabel))) return;
        try {
          const r = await api.post("/proxies/bulk-delete", { ids });
          FG.toast(doneToast(r), "success");
          testResults.clear();
          selected.clear();
          await load();
        } catch (ex) {
          FG.toast("Failed: " + ex.message, "error");
        }
      };

      const deleteSelected = () => {
        const ids = [...selected];
        if (!ids.length) return;
        return bulkDelete(ids, "Delete proxies",
          `Delete the ${ids.length} selected proxies? They will be removed from every provider pool that uses them.`,
          "Delete " + ids.length,
          (r) => `Deleted ${r.deleted} proxy${r.deleted === 1 ? "" : "ies"}` + (r.missing.length ? ` · ${r.missing.length} not found` : ""));
      };

      const removeFailed = () => {
        const ids = [...testResults.entries()].filter(([, r]) => !r.ok).map(([id]) => id)
          .filter((id) => allProxies.some((p) => p.id === id));
        if (!ids.length) return;
        const names = ids.map((id) => (allProxies.find((p) => p.id === id) || {}).name).filter(Boolean);
        const preview = names.slice(0, 5).join(", ") + (names.length > 5 ? ` +${names.length - 5} more` : "");
        return bulkDelete(ids, "Remove faulty proxies",
          `Delete the ${ids.length} proxies that failed the tunnel check (${preview})? They will be removed from every provider pool that uses them.`,
          "Delete " + ids.length,
          (r) => `Removed ${r.deleted} faulty proxy${r.deleted === 1 ? "" : "ies"}`);
      };

      const clearAll = () => {
        if (!allProxies.length) return;
        return bulkDelete(allProxies.map((p) => p.id), "Clear all proxies",
          `Delete all ${allProxies.length} proxies? They will be removed from every provider pool that uses them. This cannot be undone.`,
          "Delete all",
          (r) => `Deleted ${r.deleted} proxy${r.deleted === 1 ? "" : "ies"}`);
      };

      /* ---- test-all button + results strip ---- */
      const testAllBtn = h("button", {
        class: "btn", type: "button",
        title: "Test every proxy tunnel with one request each and mark failures",
        onclick: () => runChecks(allProxies.map((p) => p.id)),
      });
      const syncTestAllBtn = () => {
        if (testRun) {
          testAllBtn.classList.add("danger");
          testAllBtn.replaceChildren(FG.icons.x(), ` Stop ${testRun.done}/${testRun.total}`);
          testAllBtn.title = "Stop the running tunnel checks";
        } else {
          testAllBtn.classList.remove("danger");
          testAllBtn.replaceChildren(FG.icons.play(), " Test all");
          testAllBtn.title = "Test every proxy tunnel with one request each and mark failures";
        }
        testAllBtn.disabled = !testRun && !allProxies.length;
      };

      const stripEl = h("div");
      const syncStrip = () => {
        stripEl.innerHTML = "";
        if (!testResults.size && !testRun) return;
        let ok = 0, failed = 0;
        for (const r of testResults.values()) r.ok ? ok++ : failed++;
        stripEl.append(h("div", { class: "test-strip" },
          h("span", { class: "small muted mono" },
            testRun ? `testing ${testRun.done}/${testRun.total}…` : `${ok + failed} tested`),
          ok ? FG.badge(ok + " ok", "success", false) : null,
          failed ? FG.badge(failed + " failed", "error", false) : null,
          !testRun && failed
            ? h("button", { class: "btn sm danger", type: "button", title: "Delete every proxy that failed the check", onclick: () => removeFailed() },
                FG.icons.trash(), ` Remove ${failed} failed`)
            : null,
          h("button", {
            class: "btn ghost sm", type: "button", style: { marginLeft: "auto" },
            onclick: clearResults,
          }, "Clear results")));
      };

      /* ---- selection bar, toolbar, table ---- */
      const bar = FG.selectionBar({
        selected: () => selected.size,
        total: () => shownRows().length,
        selectAll: () => { shownRows().forEach((px) => selected.add(px.id)); syncBar(); },
        clear: () => { selected.clear(); syncBar(); },
        actions: () => [
          { label: "Check selected", icon: FG.icons.play, title: "Test the selected proxy tunnels", disabled: !!testRun, onclick: () => runChecks([...selected]) },
          { label: "Delete selected", cls: "danger", icon: FG.icons.trash, title: "Delete the selected proxies", onclick: () => deleteSelected() },
        ],
      });

      const syncBar = () => {
        bar.update();
        if (headBox) headBox.sync();
        for (const ref of rowRefs.values()) ref.box.checked = selected.has(ref.id);
      };

      const searchInput = h("input", {
        class: "input compact", style: { width: "220px" },
        placeholder: "Filter by name, address or provider…",
        oninput: (e) => { query = e.target.value; renderTable(); },
      });
      const statusSel = h("select", { class: "select", style: { width: "auto" }, onchange: (e) => { statusFilter = e.target.value; renderTable(); } },
        h("option", { value: "all" }, "All statuses"),
        h("option", { value: "active" }, "Active"),
        h("option", { value: "failed" }, "Failed check"),
        h("option", { value: "cooling" }, "Cooling"),
        h("option", { value: "disabled" }, "Disabled"),
        h("option", { value: "unassigned" }, "Unassigned"));
      statusSel.value = statusFilter;
      const sortSel = h("select", { class: "select", style: { width: "auto" }, onchange: (e) => { sortMode = e.target.value; renderTable(); } },
        h("option", { value: "added" }, "Added order"),
        h("option", { value: "name" }, "Name"),
        h("option", { value: "errors" }, "Most errors"),
        h("option", { value: "calls" }, "Most calls"));
      sortSel.value = sortMode;
      const countEl = h("span", { class: "small muted mono", style: { marginLeft: "auto" } });
      const toolbar = h("div", { class: "toolbar" },
        h("label", { for: "proxy-check-target" }, "Check target"), targetInput, searchInput, statusSel, sortSel, countEl);
      const panel = h("div", { class: "table-panel" });
      const clearAllBtn = h("button", {
        class: "btn danger", type: "button", title: "Delete every proxy",
        onclick: () => clearAll(),
      }, FG.icons.trash(), " Clear all");

      const paintStatus = (px, cell) => {
        cell.replaceChildren();
        const result = testResults.get(px.id);
        if (result) cell.append(resultBadge(result), " ");
        if (!px.enabled) cell.append(FG.badge("disabled", ""));
        else if (px.cooldown_remain_ms > 0) {
          const cooldown = FG.cooldownBadge();
          cooldown.update(px.cooldown_remain_ms);
          cell.append(cooldown);
        } else if (!result) cell.append(FG.badge("active", "success"));
      };
      const proxyRow = (px) => {
        const statusCell = h("td");
        paintStatus(px, statusCell);
        const checkBtn = h("button", {
          class: "btn ghost sm", type: "button",
          title: "Test the tunnel with one request through the proxy",
          onclick: () => checkOne(px, checkBtn),
        }, FG.icons.play(), " Check");
        const box = FG.rowCheck(selected, px.id, () => syncBar());
        rowRefs.set(px.id, { id: px.id, px, statusCell, box });
        const toggleBtn = h("button", {
          class: "btn ghost sm", type: "button", onclick: async () => {
            toggleBtn.disabled = true;
            try {
              await api.put("/proxies/" + px.id, { enabled: !px.enabled });
              FG.toast(px.enabled ? "Proxy disabled" : "Proxy enabled", "success");
              load();
            } catch (ex) { toggleBtn.disabled = false; FG.toast("Failed: " + ex.message, "error"); }
          },
        }, px.enabled ? "Disable" : "Enable");
        return h("tr", null,
          h("td", { class: "check-cell" }, box),
          h("td", { style: { fontWeight: "600" } }, px.name),
          proxyAddressCell(px),
          h("td", null, (px.used_by || []).length
            ? px.used_by.map((n) => h("a", { class: "chip", href: "#/providers", title: n }, n))
            : h("span", { class: "small faint" }, "—")),
          h("td", { class: "num small mono" }, FG.fmt(px.calls || 0)),
          h("td", { class: "num small mono" }, px.errors ? h("span", { style: { color: "var(--error)" } }, FG.fmt(px.errors)) : h("span", { class: "faint" }, "—")),
          h("td", { class: "num small mono", title: "Successful connections / routed proxy calls" },
            px.calls ? ((px.calls - px.errors) * 100 / px.calls).toLocaleString(undefined, { maximumFractionDigits: 2 }) + "%" : "—"),
          statusCell,
          h("td", { style: { textAlign: "right", whiteSpace: "nowrap" } },
            checkBtn, " ",
            h("button", { class: "btn ghost sm", type: "button", title: "Edit proxy", onclick: () => proxyModal(px) }, FG.icons.edit()), " ",
            toggleBtn, " ",
            h("button", {
              class: "btn sm danger", type: "button", title: "Delete proxy", onclick: async () => {
                if (!(await FG.confirm("Delete proxy", `Delete "${px.name}"? It will be removed from every provider pool that uses it.`, "Delete"))) return;
                await api.del("/proxies/" + px.id);
                FG.toast("Proxy deleted", "success");
                load();
              },
            }, FG.icons.trash())));
      };

      const renderTable = () => {
        syncTestAllBtn();
        clearAllBtn.disabled = !!testRun || !allProxies.length;
        toolbar.classList.toggle("hidden", !allProxies.length);
        rowRefs.clear();
        panel.innerHTML = "";
        if (!allProxies.length) {
          countEl.textContent = "";
          headBox = null;
          panel.append(FG.empty("🌐", "No egress proxies", "Define HTTP/HTTPS/SOCKS5 proxies here, then assign them to providers on the provider page.",
            h("div", { class: "form-row", style: { justifyContent: "center" } },
              h("button", { class: "btn", type: "button", onclick: () => importModal() }, FG.icons.plus(), " Import list"),
              h("button", { class: "btn primary", type: "button", onclick: () => proxyModal(null) }, FG.icons.plus(), " Create proxy"))));
          return;
        }
        const rows = shownRows();
        countEl.textContent = (query.trim() || statusFilter !== "all")
          ? `${rows.length} of ${allProxies.length} proxies`
          : `${allProxies.length} proxies`;
        headBox = FG.headCheck(rows, selected, () => syncBar());
        panel.append(h("table", { class: "table" },
          h("tr", null,
            h("th", { class: "check-cell" }, headBox),
            h("th", null, "Name"), h("th", null, "Address"), h("th", null, "Used by"),
            h("th", { class: "num" }, "Calls"), h("th", { class: "num" }, "Errors"), h("th", { class: "num" }, "Success"), h("th", null, "Status"),
            h("th", { style: { textAlign: "right" } }, "Actions")),
          ...rows.length ? rows.map(proxyRow) : [h("tr", null, h("td", { colspan: "9" },
            FG.empty(null, "No matching proxies", "No proxies match the current filter.")))]));
        syncBar();
      };

      const load = async () => {
        const version = ++loadVersion;
        const proxies = await api.get("/proxies").catch(() => null);
        if (gen !== FG.renderGen || version !== loadVersion) return;
        allProxies = proxies || [];
        for (const id of [...selected]) {
          if (!allProxies.some((p) => p.id === id)) selected.delete(id);
        }
        for (const id of [...testResults.keys()]) {
          if (!allProxies.some((p) => p.id === id)) testResults.delete(id);
        }
        renderTable();
      };

      content.append(
        h("div", { class: "page-head" },
          h("div", null, h("h1", null, "Proxies"), h("p", null, FG.pages.proxies.sub)),
          h("div", { class: "page-actions", style: { flexWrap: "wrap", maxWidth: "100%" } },
            h("button", { class: "btn", type: "button", onclick: autoDeleteSettings }, "Auto-delete settings"),
            testAllBtn,
            h("button", { class: "btn", type: "button", onclick: () => importModal() }, FG.icons.plus(), " Import list"),
            h("button", { class: "btn primary", type: "button", onclick: () => proxyModal(null) }, FG.icons.plus(), " Create proxy"),
            clearAllBtn)),
        toolbar, bar, stripEl, panel);
      await load();
      if (gen !== FG.renderGen) return;
    },
  };

  /* ================= COMBOS ================= */
  FG.pages.combos = {
    title: "Combos",
    sub: "A combo routes a public model name to a sequence of providers and API keys under one strategy.",
    async render(content) {
      const gen = FG.renderGen;
      const list = h("div");
      let models = [];
      let providers = [];
      let combos = [];

      const load = async () => {
        [combos, models, providers] = await Promise.all([
          api.get("/combos?discovery=true"), api.get("/models"), api.get("/providers")]);
        if (gen !== FG.renderGen) return;
        render();
      };

      const provName = (id) => { const p = (providers || []).find((x) => x.provider.id === id); return p ? p.provider.name : "#" + id; };
      const modelName = (id) => { const m = (models || []).find((x) => x.id === id); return m ? m.name : "#" + id; };

      const discoveryDetails = (c) => {
        if (!c.enabled || !c.steps?.length) return null;
        const d = c.discovery;
        if (!d) return h("p", { class: "small muted" }, "No active steps. Check provider and model status.");
        const active = Object.values(d.steps);
        const fmt = (n) => n ? n.toLocaleString() : "unknown";
        const input = d.input_modalities?.join(" + ") || "unknown";
        const note = d.shadowed_by ? ` · Default route is ${d.shadowed_by}`
          : c.serves.includes("*") ? " · Wildcard route" : "";
        const summary = `Context ${fmt(d.context_window)} · Output ${fmt(d.max_output_tokens)} · Input ${input}${note}`;
        const limitColumn = (field) => {
          const varies = d[field] && active.some((s) => s[field] > d[field]);
          return (s) => h("td", { class: "num" },
            !s[field] ? FG.badge("Unknown", "warning")
              : varies && s[field] === d[field] ? FG.badge(fmt(s[field]) + " · lowest", "info")
              : fmt(s[field]));
        };
        const context = limitColumn("context_window");
        const output = limitColumn("max_output_tokens");
        return h("details", { class: "combo-discovery" }, h("summary", null, summary),
          h("p", { class: "small muted" },
            "Clients routed to this combo see the lowest known limits and shared input types across active steps. " +
            "An unknown limit on any step hides that field from /v1/models. Open a provider to refresh metadata or edit limits."),
          h("div", { class: "table-panel" }, h("table", { class: "table" },
            h("thead", null, h("tr", null, h("th", null, "Step"), h("th", null, "Provider / Model"),
              h("th", { class: "num" }, "Context"), h("th", { class: "num" }, "Output"), h("th", null, "Input"))),
            h("tbody", null, c.steps.map((st, i) => {
              const s = d.steps[st.id];
              return h("tr", null, h("td", null, i + 1, st.tier ? " · T" + st.tier : ""),
                h("td", null, h("a", { href: "#/providers/" + st.provider_id }, provName(st.provider_id)),
                  " / ", h("span", { class: "mono" }, modelName(st.model_id))),
                s ? [context(s), output(s), h("td", null,
                  [s.text_input && "text", s.image_input && "image"].filter(Boolean).join(" + ") || "Unknown")]
                  : h("td", { colspan: "3", class: "muted" }, "Inactive · excluded"));
            })))));
      };

      const stepChips = (c) => {
        const out = [];
        const steps = c.steps || [];
        if (!steps.length) return [FG.badge("No steps · edit to restore routing", "warning")];
        steps.forEach((st, idx) => {
          if (idx > 0) out.push(h("span", { class: "combo-step-arrow" }, "→"));
          const keys = (st.key_ids || []).length
            ? ` · ${st.key_ids.length} key${st.key_ids.length > 1 ? "s" : ""}`
            : " · all keys";
          out.push(h("span", { class: "chip" },
            provName(st.provider_id), " / ", modelName(st.model_id),
            st.weight > 1 ? ` ×${st.weight}` : "",
            st.tier > 0 ? ` · T${st.tier}` : "",
            h("span", { class: "faint" }, keys)));
        });
        return out;
      };

      const testModal = async (c) => {
        const bodyEl = h("div", { class: "loading-block" }, h("span", { class: "spinner" }));
        const operation = h("select", { class: "select" }, ...["chat", "responses", "embeddings", "count_tokens"].map((op) => h("option", { value: op }, op)));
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
              h("div", { class: "table-panel" }, h("table", { class: "table" },
                h("tr", null, h("th", null, "#"), h("th", null, "Model"), h("th", null, "Provider"),
                  h("th", null, "Keys"), h("th", { class: "num" }, "Weight"), h("th", { class: "num" }, "Latency EWMA"), h("th", null, "Health")),
                ...r.plan.map((s, i) => h("tr", null,
                  h("td", null, h("span", { class: "idx", style: { display: "inline-grid", width: "22px", height: "22px", borderRadius: "2px", border: "1px solid var(--border-strong)", background: "var(--surface-2)", placeItems: "center", fontSize: "11px", fontFamily: "var(--mono)", fontWeight: "700" } }, i + 1)),
                  h("td", { class: "mono" }, s.model),
                  h("td", { class: "muted" }, s.provider, " ", FG.protocolChip(s.protocol)),
                  h("td", { class: "mono small" }, s.keys, " · ", s.key_policy, " · tier ", s.tier),
                  h("td", { class: "num mono" }, s.weight),
                  h("td", { class: "num mono" }, s.ewma_ttfb_ms > 0 ? Math.round(s.ewma_ttfb_ms) + "ms" : "—"),
                  h("td", null, s.unavailable ? FG.badge(s.unavailable, "warning") : FG.badge(s.keys_active + " ok", s.keys_active ? "success" : "error"), " ", s.keys_cooled ? FG.badge(s.keys_cooled + " cooled", "warning") : null))))));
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
          sticky_ttl_s: existing ? (existing.sticky_ttl_s || 600) : 600,
          steps: existing ? (existing.steps || []).map((s) => ({
            ...s,
            key_ids: Array.isArray(s.key_ids) ? [...s.key_ids] : [],
            key_policy: s.key_policy || "weighted",
            tier: s.tier || 0,
            weight: s.weight || 1,
          })) : [],
        };

        const nameIn = h("input", { class: "input mono", placeholder: "e.g. main-gpt4o", value: draft.name });
        const servesIn = h("input", { class: "input mono", placeholder: 'public model name or pattern like "gpt-*"', value: draft.serves });
        const attemptsIn = h("input", { class: "input mono", type: "number", min: "1", max: "10", value: draft.max_attempts });
        const timeoutIn = h("input", { class: "input mono", type: "number", min: "1000", step: "1000", value: draft.timeout_ms });
        const stickyIn = h("input", { class: "input mono", type: "number", min: "10", step: "30", value: draft.sticky_ttl_s });
        const stickyField = FG.field("Sticky TTL (seconds)", stickyIn, "Session pin duration (X-Session-ID).");

        const syncStickyVis = () => {
          stickyField.classList.toggle("hidden", draft.strategy !== "sticky");
        };
        syncStickyVis();

        const strategyGrid = h("div", { class: "strategy-grid" });
        const renderStrategies = () => {
          strategyGrid.innerHTML = "";
          for (const [name, desc] of Object.entries(FG.strategyDescriptions)) {
            strategyGrid.append(h("div", {
              class: "strategy-card" + (name === draft.strategy ? " selected" : ""),
              onclick: () => { draft.strategy = name; renderStrategies(); syncStickyVis(); },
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
          sel.append(h("option", { value: 0 }, "— select provider —"));
          for (const p of providers) sel.append(h("option", { value: p.provider.id }, p.provider.name));
        };

        const keyCheckboxes = (st, pid) => {
          const wrap = h("div", { class: "step-keys-wrap" });
          const p = providers.find((x) => x.provider.id === pid);
          if (!p || !p.keys.length) {
            wrap.append(h("span", { class: "small faint" }, pid ? "No keys configured on this provider." : "Select a provider to choose keys."));
            return wrap;
          }

          const validKeyIDs = new Set(p.keys.map((k) => k.id));
          st.key_ids = (st.key_ids || []).filter((kid) => validKeyIDs.has(kid));

          const head = h("div", { class: "step-keys-head" });
          const titleEl = h("span", null, "Key scope");
          const summaryEl = h("span", { class: "step-keys-summary" });
          head.append(titleEl, summaryEl);

          const picks = h("div", { class: "key-picks" });
          const allBox = h("input", { type: "checkbox" });
          const allLabel = h("label", { class: "key-pick" }, allBox, h("span", null, "All keys"));
          const keyItems = [];

          const syncUI = () => {
            const selectedCount = st.key_ids.length;
            const isAll = selectedCount === 0;
            allBox.checked = isAll;
            allLabel.classList.toggle("selected", isAll);
            for (const item of keyItems) {
              const on = !isAll && st.key_ids.includes(item.id);
              item.box.checked = on;
              item.label.classList.toggle("selected", on);
            }
            summaryEl.textContent = isAll
              ? `All keys (${p.keys.length} available)`
              : `${selectedCount} of ${p.keys.length} selected`;
          };

          allBox.addEventListener("change", () => {
            if (allBox.checked) {
              st.key_ids = [];
            } else {
              // Unchecking "All keys" switches to explicit selection of all current keys so user can uncheck specific ones
              if (p.keys.length > 0) {
                st.key_ids = p.keys.map((k) => k.id);
              }
            }
            syncUI();
          });
          picks.append(allLabel);

          for (const k of p.keys) {
            const box = h("input", { type: "checkbox" });
            const label = h("label", { class: "key-pick" },
              box,
              h("span", null, "#" + k.id + (k.name ? " " + k.name : "")),
              k.status !== "active" ? FG.badge(k.status, "", false) : null);
            box.addEventListener("change", () => {
              if (box.checked) {
                st.key_ids = [...new Set([...(st.key_ids || []), k.id])];
              } else {
                st.key_ids = (st.key_ids || []).filter((x) => x !== k.id);
              }
              syncUI();
            });
            keyItems.push({ id: k.id, box, label });
            picks.append(label);
          }

          syncUI();
          wrap.append(head, picks);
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

            const w = h("input", {
              class: "input compact mono", type: "number", min: "1", value: st.weight || 1,
              onchange: (e) => { st.weight = Math.max(1, parseInt(e.target.value) || 1); },
            });
            const policy = h("select", {
              class: "select",
              onchange: (e) => { st.key_policy = e.target.value; },
            },
              h("option", { value: "weighted" }, "Weighted rotation"),
              h("option", { value: "ordered" }, "First available"));
            policy.value = st.key_policy || "weighted";
            const tier = h("input", {
              class: "input compact mono", type: "number", min: "0", value: st.tier || 0,
              onchange: (e) => { st.tier = Math.max(0, Number(e.target.value) || 0); },
            });
            const up = h("button", {
              class: "arrow-btn", type: "button", title: "Move up",
              disabled: i === 0,
              onclick: () => { [draft.steps[i - 1], draft.steps[i]] = [draft.steps[i], draft.steps[i - 1]]; renderSteps(); },
            }, FG.icons.arrowUp());
            const down = h("button", {
              class: "arrow-btn", type: "button", title: "Move down",
              disabled: i === draft.steps.length - 1,
              onclick: () => { [draft.steps[i + 1], draft.steps[i]] = [draft.steps[i], draft.steps[i + 1]]; renderSteps(); },
            }, FG.icons.arrowDown());
            const removeBtn = h("button", {
              class: "arrow-btn", type: "button", title: "Remove step",
              style: { color: "var(--error)" },
              onclick: () => { draft.steps.splice(i, 1); renderSteps(); },
            }, FG.icons.x());

            stepList.append(h("div", { class: "step-row" },
              h("div", { class: "step-head" },
                h("span", { class: "idx" }, i + 1),
                h("div", { class: "step-selects" }, provSel, modelSel),
                h("div", { class: "step-actions" }, up, down, removeBtn)),
              keyCheckboxes(st, st.provider_id),
              h("div", { class: "step-params" },
                FG.field("Key selection", policy, null, true),
                FG.field("Tier (0 first)", tier, null, true),
                FG.field("Step weight", w, null, true))));
          });
        };
        renderSteps();

        const addStepBtn = h("button", {
          class: "btn sm", type: "button", onclick: () => {
            const st = { provider_id: 0, model_id: 0, key_ids: [], weight: 1, key_policy: "weighted", tier: 0 };
            if (providers.length) st.provider_id = providers[0].provider.id;
            draft.steps.push(st);
            renderSteps();
          },
        }, FG.icons.plus(), " Add step");

        const save = h("button", { class: "btn primary", type: "button" }, isEdit ? "Save changes" : "Create combo");
        save.addEventListener("click", async () => {
          err.hide();
          if (!nameIn.value.trim()) { err.show("Name is required."); return; }
          if (!servesIn.value.trim()) { err.show("The combo must serve a public model name or pattern."); return; }
          if (!draft.steps.length) { err.show("Add at least one step."); return; }
          if (draft.steps.some((s) => !s.provider_id || !s.model_id)) { err.show("Every step needs a provider and a model."); return; }
          const body = {
            name: nameIn.value.trim(),
            serves: servesIn.value.trim(),
            strategy: draft.strategy,
            enabled: isEdit ? existing.enabled : true,
            sticky_ttl_s: parseInt(stickyIn.value) || 600,
            max_attempts: parseInt(attemptsIn.value) || 3,
            timeout_ms: parseInt(timeoutIn.value) || 300000,
            steps: draft.steps.map((s) => ({
              provider_id: s.provider_id,
              model_id: s.model_id,
              key_ids: s.key_ids || [],
              weight: s.weight || 1,
              key_policy: s.key_policy || "weighted",
              tier: s.tier || 0,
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
            FG.field("Routing strategy", strategyGrid),
            h("div", { class: "divider" }),
            FG.field("Execution steps", stepList),
            h("div", { class: "form-row", style: { marginBottom: "4px" } }, addStepBtn),
            h("div", { class: "divider" }),
            h("div", { class: "grid3" },
              FG.field("Max attempts", attemptsIn, "Across steps and keys."),
              FG.field("Request timeout (ms)", timeoutIn),
              stickyField),
            err),
          [h("button", { class: "btn ghost", type: "button", onclick: () => modal.close() }, "Cancel"), save],
          { wide: true });
      };

      const render = () => {
        list.innerHTML = "";
        if (!(combos || []).length) {
          list.append(FG.empty("🧩", "No combos", "A combo maps a public model name to providers, keys, and a routing strategy.",
            h("button", { class: "btn primary", type: "button", onclick: () => builder(null) }, FG.icons.plus(), " Create combo")));
          return;
        }
        for (const c of combos) {
          const toggle = h("button", {
            class: "btn ghost sm", type: "button", onclick: async () => {
              toggle.disabled = true;
              try {
                const { discovery, ...config } = c;
                await api.put("/combos/" + c.id, { ...config, enabled: !c.enabled });
                FG.toast(!c.enabled ? "Combo enabled" : "Combo disabled", "success");
                load();
              } catch (ex) {
                toggle.disabled = false;
                FG.toast("Failed: " + ex.message, "error");
              }
            },
          }, c.enabled ? "Disable" : "Enable");
          list.append(h("div", { class: "card combo-card" },
            h("div", { class: "combo-head" },
              h("span", { class: "mono", style: { fontWeight: "700", fontSize: "14.5px" } }, c.name),
              FG.badge("serves " + c.serves, "info"),
              FG.strategyBadge(c.strategy),
              c.enabled ? null : FG.badge("disabled", "warning"),
              h("span", { class: "small faint mono" }, `max ${c.max_attempts} attempts · ${Math.round((c.timeout_ms || 300000) / 1000)}s timeout`),
              h("div", { style: { marginLeft: "auto", display: "flex", gap: "6px", flexWrap: "wrap" } },
                h("button", { class: "btn sm", type: "button", onclick: () => testModal(c) }, FG.icons.play(), " Test"),
                h("button", { class: "btn sm", type: "button", onclick: () => builder(c) }, FG.icons.edit(), " Edit"),
                toggle,
                h("button", {
                  class: "btn sm danger", type: "button", title: "Delete combo", onclick: async () => {
                    if (!(await FG.confirm("Delete combo", `Delete "${c.name}"? Clients requesting "${c.serves}" will get 404s.`, "Delete"))) return;
                    await api.del("/combos/" + c.id);
                    FG.toast("Combo deleted", "success");
                    load();
                  },
                }, FG.icons.trash()))),
            discoveryDetails(c),
            h("div", { class: "combo-steps" }, stepChips(c))));
        }
      };

      content.append(
        h("div", { class: "page-head" },
          h("div", null, h("h1", null, "Combos"), h("p", null, FG.pages.combos.sub)),
          h("div", { class: "page-actions" }, h("button", { class: "btn primary", type: "button", onclick: () => builder(null) }, FG.icons.plus(), " Create combo"))),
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

      const revealKey = async (id) => (await api.post("/endpoint-keys/" + id + "/reveal")).key;
      const saveOriginal = (key) => {
        const input = h("input", { class: "input mono", type: "password", autocomplete: "off", required: true,
          "aria-label": "Original API key", placeholder: key.key_prefix + "…" });
        const error = FG.formError();
        const save = h("button", { class: "btn primary", type: "submit", form: "save-original-key" }, "Save key");
        const form = h("form", { id: "save-original-key", onsubmit: async (event) => {
          event.preventDefault();
          if (save.disabled) return;
          save.disabled = true;
          error.hide();
          try {
            await api.put("/endpoint-keys/" + key.id + "/secret", { key: input.value.trim() });
          } catch (ex) {
            error.show(ex.message);
            save.disabled = false;
            return;
          }
          modal.close();
          FG.toast("Key saved for copying", "success");
          load();
        } }, FG.field("Original API key", input,
          "This key was created before encrypted copies were stored. Paste it once from an app that uses it."), error);
        const modal = FG.modal("Save original key — " + key.name, form, [
          h("button", { class: "btn ghost", type: "button", onclick: () => modal.close() }, "Cancel"), save,
        ]);
        input.focus();
      };
      const examples = FG.requestExamples(revealKey, saveOriginal);
      let loadVersion = 0;
      const selected = new Set();  // endpoint key ids checked in the table
      let allKeys = [];
      let query = "";
      let headBox = null;
      const rowBoxes = new Map();   // id -> checkbox, for select-all updates

      const keyModal = (existing) => {
        const isEdit = !!existing;
        const err = FG.formError();
        const name = h("input", { class: "input", placeholder: "e.g. my-app, ci-pipeline", value: existing ? existing.name : "" });
        const rpm = h("input", { class: "input mono", type: "number", min: "0", placeholder: "0 = unlimited", value: existing ? existing.rpm_limit : "" });
        const tpm = h("input", { class: "input mono", type: "number", min: "0", placeholder: "0 = unlimited", value: existing ? existing.tpm_limit : "" });
        const quota = h("input", { class: "input mono", type: "number", min: "0", placeholder: "0 = unlimited", value: existing ? existing.quota_tokens : "" });
        const comboSel = h("select", { class: "select" },
          h("option", { value: "0" }, "auto (route by requested model)"),
          (combos || []).map((c) => h("option", { value: c.id }, `${c.name} (serves ${c.serves})`)));
        comboSel.value = String(existing ? (existing.default_combo_id || 0) : 0);
        const allowed = h("textarea", {
          class: "textarea", style: { minHeight: "76px" },
          placeholder: "one model per line — empty allows all",
          value: existing ? (existing.allowed_models || []).join("\n") : "",
        });
        const save = h("button", { class: "btn primary", type: "button" }, isEdit ? "Save changes" : "Create key");
        save.addEventListener("click", async () => {
          err.hide();
          if (!name.value.trim()) { err.show("Name is required."); return; }
          FG.withSpinner(save, true, isEdit ? "Saving…" : "Creating…");
          const payload = {
            name: name.value.trim(),
            rpm_limit: parseInt(rpm.value) || 0,
            tpm_limit: parseInt(tpm.value) || 0,
            quota_tokens: parseInt(quota.value) || 0,
            default_combo_id: parseInt(comboSel.value) || 0,
            allowed_models: allowed.value.split("\n").map((s) => s.trim()).filter(Boolean),
          };
          try {
            if (isEdit) {
              await api.put("/endpoint-keys/" + existing.id, payload);
              FG.toast("API key updated", "success");
              modal.close();
            } else {
              const r = await api.post("/endpoint-keys", payload);
              modal.close();
              examples.useCreated(r.endpoint.id);
              secretModal(r.key, r.endpoint.name);
            }
            load();
          } catch (ex) { err.show(ex.message); FG.withSpinner(save, false); }
        });
        const modal = FG.modal(isEdit ? "Edit API key — " + existing.name : "Create API key",
          h("div", null,
            FG.field("Name", name),
            h("div", { class: "grid3" },
              FG.field("RPM limit", rpm), FG.field("TPM limit", tpm), FG.field("Token quota", quota)),
            FG.field("Default combo", comboSel, "Pins all requests from this key to one combo. Leave on auto to route by model name."),
            FG.field("Allowed models", allowed, "Empty = all public models."),
            err),
          [h("button", { class: "btn ghost", type: "button", onclick: () => modal.close() }, "Cancel"), save]);
      };

      const secretModal = (key, name) => {
        const input = h("input", { class: "input", readonly: "", value: key, onclick: (e) => e.target.select() });
        const copyBtn = h("button", { class: "btn primary", type: "button", onclick: () => FG.copy(key, copyBtn) }, FG.icons.copy(), " Copy");
        const modal = FG.modal("API key created",
          h("div", { class: "secret-box" },
            h("p", { class: "small muted" }, `You can copy "${name}" again from the API Keys table.`),
            h("div", { class: "secret-row" }, input, copyBtn)),
          [h("button", { class: "btn", type: "button", onclick: () => modal.close() }, "Done")]);
      };

      let usageMap = {};
      const countEl = h("span", { class: "small muted mono", style: { marginLeft: "auto" } });
      const searchInput = h("input", {
        class: "input compact", style: { width: "220px" }, placeholder: "Filter keys…",
        oninput: (e) => { query = e.target.value; renderTable(); },
      });
      const toolbar = h("div", { class: "toolbar" }, searchInput, countEl);

      const deleteSelected = async () => {
        const ids = [...selected];
        if (!ids.length) return;
        if (!(await FG.confirm("Delete API keys",
          `Delete the ${ids.length} selected API keys? Apps using them will immediately lose access.`,
          "Delete " + ids.length))) return;
        try {
          const r = await api.post("/endpoint-keys/bulk-delete", { ids });
          FG.toast(`Deleted ${r.deleted} API key${r.deleted === 1 ? "" : "s"}` + (r.missing.length ? ` · ${r.missing.length} not found` : ""), "success");
          selected.clear();
          await load();
        } catch (ex) { FG.toast("Failed: " + ex.message, "error"); }
      };

      const bar = FG.selectionBar({
        selected: () => selected.size,
        total: () => shownKeys().length,
        selectAll: () => { shownKeys().forEach((k) => selected.add(k.id)); syncBar(); },
        clear: () => { selected.clear(); syncBar(); },
        actions: () => [
          { label: "Delete selected", cls: "danger", icon: FG.icons.trash, title: "Delete the selected API keys", onclick: () => deleteSelected() },
        ],
      });
      const syncBar = () => {
        bar.update();
        if (headBox) headBox.sync();
        for (const [id, box] of rowBoxes) box.checked = selected.has(id);
      };

      const shownKeys = () => {
        const q = query.trim().toLowerCase();
        if (!q) return allKeys;
        return allKeys.filter((k) =>
          k.name.toLowerCase().includes(q) || (k.key_prefix || "").toLowerCase().includes(q));
      };

      const keyRow = (comboName) => (k) => {
        const keyAction = h("button", { class: "btn ghost sm", type: "button",
          onclick: () => k.can_copy ? FG.copy(() => revealKey(k.id), keyAction) : saveOriginal(k),
        }, k.can_copy ? FG.icons.copy() : null, k.can_copy ? " Copy key" : "Save original key");
        const toggleBtn = h("button", {
          class: "btn ghost sm", type: "button", onclick: async () => {
            toggleBtn.disabled = true;
            try {
              await api.put("/endpoint-keys/" + k.id, { enabled: !k.enabled });
              FG.toast(k.enabled ? "Key disabled" : "Key enabled", "success");
              load();
            } catch (ex) {
              toggleBtn.disabled = false;
              FG.toast("Failed: " + ex.message, "error");
            }
          },
        }, k.enabled ? "Disable" : "Enable");
        const box = FG.rowCheck(selected, k.id, () => syncBar());
        rowBoxes.set(k.id, box);
        return h("tr", null,
          h("td", { class: "check-cell" }, box),
          h("td", { style: { fontWeight: "600" } }, k.name),
          h("td", null, h("span", { class: "chip" }, FG.icons.lock(), " ", k.key_prefix + "…"), " ", keyAction),
          h("td", null, k.default_combo_id
            ? FG.badge("→ " + (comboName(k.default_combo_id) || "#" + k.default_combo_id), "info")
            : FG.badge("auto", "", false),
            " ", (k.allowed_models || []).length ? h("span", { class: "small muted" }, `${k.allowed_models.length} models`) : h("span", { class: "small faint" }, "all models")),
          h("td", null,
            h("span", { class: "small mono" }, `rpm ${k.rpm_limit || "∞"} · tpm ${k.tpm_limit || "∞"}`)),
          h("td", { class: "num small mono" }, (() => {
            const u = usageMap[k.id];
            if (!u || !u.requests) return h("span", { class: "faint" }, "—");
            return h("span", null,
              FG.fmt(u.requests) + " req",
              u.errors ? h("span", { style: { color: "var(--error)" } }, " · " + FG.fmt(u.errors) + " fail") : null,
              h("span", { class: "faint" }, " · " + FG.fmt(u.input_tokens + u.output_tokens) + " tok"));
          })()),
          h("td", { class: "num" }, FG.quotaBar(k.quota_used_tokens, k.quota_tokens)),
          h("td", null, k.enabled ? FG.badge("active", "success") : FG.badge("disabled", "")),
          h("td", { style: { textAlign: "right", whiteSpace: "nowrap" } },
            h("button", { class: "btn ghost sm", type: "button", title: "Edit key", onclick: () => keyModal(k) }, FG.icons.edit()), " ",
            toggleBtn, " ",
            h("button", {
              class: "btn sm danger", type: "button", title: "Delete key", onclick: async () => {
                if (!(await FG.confirm("Delete API key", `Apps using "${k.name}" will immediately lose access. Delete?`, "Delete"))) return;
                await api.del("/endpoint-keys/" + k.id);
                FG.toast("Key deleted", "success");
                load();
              },
            }, FG.icons.trash())));
      };

      const renderTable = () => {
        rowBoxes.clear();
        panel.innerHTML = "";
        toolbar.classList.toggle("hidden", !allKeys.length);
        countEl.textContent = allKeys.length
          ? ((query.trim() ? shownKeys().length + " of " + allKeys.length : allKeys.length) + " key" + (allKeys.length === 1 ? "" : "s"))
          : "";
        if (!allKeys.length) {
          headBox = null;
          panel.append(FG.empty("🔑", "No API keys", "Create a key and point your apps at the gateway's /v1 endpoints.",
            h("button", { class: "btn primary", type: "button", onclick: () => keyModal(null) }, FG.icons.plus(), " Create API key")));
          return;
        }
        const comboName = (id) => { const c = combos.find((x) => x.id === id); return c ? c.name : null; };
        const rows = shownKeys();
        headBox = FG.headCheck(rows, selected, () => syncBar());
        panel.append(h("table", { class: "table" },
          h("tr", null, h("th", { class: "check-cell" }, headBox), h("th", null, "Name"), h("th", null, "Key"), h("th", null, "Routing"),
            h("th", null, "Limits"), h("th", { class: "num" }, "24h usage"), h("th", { class: "num" }, "Quota"), h("th", null, "Status"), h("th", { style: { textAlign: "right" } }, "Actions")),
          ...rows.length ? rows.map(keyRow(comboName)) : [h("tr", null, h("td", { colspan: "9" },
            FG.empty(null, "No matching keys", `No API keys match "${query}".`)))]));
        syncBar();
      };

      const load = async () => {
        const version = ++loadVersion;
        const [keys, fetchedCombos, stats] = await Promise.all([
          api.get("/endpoint-keys"),
          api.get("/combos"),
          api.get("/stats?range=24h").catch(() => null),
        ]);
        if (gen !== FG.renderGen || version !== loadVersion) return;
        combos = fetchedCombos || [];
        allKeys = keys || [];
        examples.update(allKeys);
        usageMap = {};
        for (const u of (stats && stats.by_endpoint) || []) {
          usageMap[u.endpoint_id] = u;
        }
        for (const id of [...selected]) {
          if (!allKeys.some((k) => k.id === id)) selected.delete(id);
        }
        renderTable();
      };

      content.append(
        h("div", { class: "page-head" },
          h("div", null, h("h1", null, "API Keys"), h("p", null, FG.pages.keys.sub)),
          h("div", { class: "page-actions" }, h("button", { class: "btn primary", type: "button", onclick: () => keyModal(null) }, FG.icons.plus(), " Create API key"))),
        examples.element,
        toolbar,
        bar,
        panel);
      await load();
      if (gen !== FG.renderGen) return;
    },
  };

  /* ================= PLAYGROUND ================= */
  FG.pages.playground = {
    title: "Playground",
    sub: "Test a combo and inspect the request, response and latency for each attempt.",
    async render(content) {
      const gen = FG.renderGen;
      let combos = [], providers = [], endpointKeys = [];
      let activeRequest = null;

      const comboSel = h("select", { class: "select" });
      const provSel = h("select", { class: "select" });
      const keySel = h("select", { class: "select" });
      const msgIn = h("textarea", { class: "textarea mono", style: { minHeight: "92px" }, value: "Hello" });
      const streamIn = h("input", { type: "checkbox", role: "switch", name: "stream" });
      const maxTokensIn = h("input", { class: "input mono", type: "number", name: "max_tokens",
        "aria-label": "Max output tokens", min: 1, step: 1, value: 4096, placeholder: "Provider default" });
      const stopBtn = h("button", { class: "btn hidden", type: "button", onclick: () => activeRequest?.abort() }, "Stop");
      const sendBtn = h("button", { class: "btn primary", type: "button", onclick: () => send() }, FG.icons.play(), " Send");
      const errEl = FG.formError();
      const latEl = h("div", { class: "pg-lat" });
      const resultEl = h("div");

      const enabledCombos = () => (combos || []).filter((c) => c.enabled);
      const enabledKeys = () => (endpointKeys || []).filter((k) => k.enabled);

      // every provider key some step of this combo can actually use
      const comboKeyPool = (combo) => {
        const out = [];
        const seen = new Set();
        for (const st of (combo && combo.steps) || []) {
          const pv = providers.find((x) => x.provider.id === st.provider_id);
          if (!pv) continue;
          const pool = (st.key_ids || []).length ? st.key_ids : (pv.keys || []).map((k) => k.id);
          for (const kid of pool) {
            if (seen.has(kid)) continue;
            seen.add(kid);
            const k = (pv.keys || []).find((x) => x.id === kid);
            if (k) out.push({ id: kid, provider: pv.provider.name, key: k });
          }
        }
        return out;
      };

      const syncProviderKeys = () => {
        const combo = enabledCombos().find((c) => String(c.id) === comboSel.value);
        provSel.replaceChildren(h("option", { value: "0" }, "Auto — combo routing picks"));
        for (const item of comboKeyPool(combo)) {
          let label = item.provider + " · " + (item.key.name || "#" + item.id);
          if (item.key.cooldown_remain_ms > 0) label += " (cooling)";
          else if (item.key.status !== "active") label += " (" + item.key.status + ")";
          provSel.append(h("option", { value: item.id }, label));
        }
      };

      const load = async () => {
        const [c, p, k] = await Promise.all([
          api.get("/combos"), api.get("/providers"), api.get("/endpoint-keys")]);
        if (gen !== FG.renderGen) return;
        combos = c || [];
        providers = p || [];
        endpointKeys = k || [];
        const ec = enabledCombos(), ek = enabledKeys();
        comboSel.replaceChildren(...ec.map((combo) =>
          h("option", { value: combo.id }, combo.name + " · serves " + combo.serves)));
        if (!ec.length) comboSel.append(h("option", { value: "0" }, "No enabled combos — create one first"));
        else comboSel.value = String(ec[0].id);
        keySel.replaceChildren(...ek.map((x) =>
          h("option", { value: x.id }, x.name + " · " + x.key_prefix + "…")));
        if (!ek.length) keySel.append(h("option", { value: "0" }, "No enabled API keys — create one first"));
        else keySel.value = String(ek[0].id);
        syncProviderKeys();
      };

      const makeReply = () => {
        const text = document.createTextNode("");
        const reasoning = document.createTextNode("");
        const node = h("div", null);
        const append = (message) => {
          if (!message) return;
          const thought = message.reasoning_content || message.reasoning;
          if (typeof thought === "string" && thought) {
            if (!reasoning.length) node.prepend(
              h("details", { class: "pg-reasoning" }, h("summary", null, "Reasoning"),
                h("div", { class: "pg-reply muted" }, reasoning)));
            reasoning.appendData(thought);
          }
          const content = Array.isArray(message.content)
            ? message.content.map((part) => part?.text || part?.refusal || "").join("")
            : message.content;
          const answer = content || message.refusal;
          if (typeof answer === "string" && answer) {
            if (!text.length) node.append(
              h("div", { class: "pg-block-head" }, h("span", { class: "small faint mono" }, "Reply")),
              h("div", { class: "pg-reply" }, text));
            text.appendData(answer);
          }
        };
        return { node, append };
      };

      // The gateway writes whole SSE events. The first write can include the
      // preamble as well as the first delta, including on translated routes.
      const appendChunk = (reply, chunk) => {
        for (const frame of chunk.split(/\r?\n\r?\n/)) {
          const data = frame.split(/\r?\n/).filter((line) => line.startsWith("data:"))
            .map((line) => line.slice(5).replace(/^ /, "")).join("\n");
          if (!data || data.trim() === "[DONE]") continue;
          reply.append(JSON.parse(data)?.choices?.[0]?.delta);
        }
      };

      const send = async () => {
        if (activeRequest) return;
        errEl.hide();
        const comboID = parseInt(comboSel.value) || 0;
        const keyID = parseInt(keySel.value) || 0;
        if (!comboID) { errEl.show("Select a combo."); return; }
        if (!keyID) { errEl.show("Select an API key to test with."); return; }
        if (!maxTokensIn.reportValidity()) return;
        const body = {
          combo_id: comboID,
          endpoint_key_id: keyID,
          provider_key_id: parseInt(provSel.value) || 0,
          message: msgIn.value.trim(),
          stream: streamIn.checked,
        };
        if (maxTokensIn.value !== "") body.max_tokens = maxTokensIn.valueAsNumber;

        const controller = new AbortController();
        activeRequest = controller;
        const cancel = () => controller.abort();
        window.addEventListener("hashchange", cancel, { once: true });
        const fields = [comboSel, provSel, keySel, msgIn, streamIn, maxTokensIn];
        for (const field of fields) field.disabled = true;
        FG.withSpinner(sendBtn, true, "Sending…");
        stopBtn.classList.remove("hidden");
        const reply = makeReply();
        const pending = h("div", { class: "small muted", role: "status" },
          body.stream ? "Waiting for the first token…" : "Waiting for a reply…");
        latEl.replaceChildren();
        resultEl.replaceChildren(pending, reply.node);
        try {
          let result;
          if (body.stream) {
            await api.postLines("/playground/chat", body, controller.signal, (line) => {
              if (line.result) {
                result = line.result;
              } else if (line.chunk) {
                pending.textContent = "Streaming…";
                appendChunk(reply, line.chunk);
              }
            });
            if (!result) throw new Error("The stream ended before the gateway report arrived.");
          } else {
            result = await api.post("/playground/chat", body, controller.signal);
          }
          if (gen === FG.renderGen) renderResult(result, reply);
        } catch (ex) {
          if (gen !== FG.renderGen) return;
          pending.textContent = controller.signal.aborted ? "Stopped" : "Request interrupted";
          if (!controller.signal.aborted) errEl.show(ex.message);
        } finally {
          window.removeEventListener("hashchange", cancel);
          controller.abort();
          activeRequest = null;
          for (const field of fields) field.disabled = false;
          stopBtn.classList.add("hidden");
          FG.withSpinner(sendBtn, false);
        }
      };

      const pretty = (s) => {
        try { return JSON.stringify(JSON.parse(s), null, 2); } catch (_) { return s; }
      };
      const fmtCooldown = (ms) => {
        const s = Math.ceil(ms / 1000);
        return s >= 60 ? Math.floor(s / 60) + "m " + String(s % 60).padStart(2, "0") + "s" : s + "s";
      };
      // why a pinned key is (not) usable right now; matches the server view
      const keyStateText = (k) =>
        k.cooldown_remain_ms > 0 ? "cooling " + fmtCooldown(k.cooldown_remain_ms)
        : k.status !== "active" ? k.status
        : k.rate_limited ? "rate-limited"
        : !k.in_pool ? "not in this combo's key pools"
        : "active";
      const codeBlock = (label, text) => h("div", null,
        h("div", { class: "pg-block-head" }, h("span", { class: "small faint mono" }, label)),
        h("pre", { class: "example-code pg-pre" }, pretty(text)));

      const renderResult = (r, reply) => {
        let errorMessage = "";
        if (r.content_type !== "text/event-stream") {
          try {
            const response = JSON.parse(r.response_body);
            reply.append(response.choices?.[0]?.message);
            errorMessage = response.error?.message || "";
          } catch (_) { /* Raw provider output is shown below. */ }
        }
        resultEl.replaceChildren();
        latEl.replaceChildren();
        const attempts = r.attempts || [];
        const last = attempts.length ? attempts[attempts.length - 1] : null;
        latEl.append(...[
          FG.badge("HTTP " + r.status, r.ok ? "success" : "error", false),
          r.stream ? FG.badge(r.ok ? "Stream complete" : "Stream failed", r.ok ? "success" : "error", false) : null,
          h("span", { class: "chip accent" }, "gateway " + r.gateway_ms + " ms"),
          last ? h("span", { class: "chip" }, (r.content_type === "text/event-stream" ? "first token " : "upstream first byte ") + last.ttfb_ms + " ms") : null,
          last ? h("span", { class: "chip" }, "upstream total " + last.total_ms + " ms") : null,
          h("span", { class: "chip" }, attempts.length + " attempt" + (attempts.length === 1 ? "" : "s")),
        ].filter(Boolean));

        const parts = [];
        if (r.route_note) parts.push(h("div", { class: "error-text", style: { margin: "0" } }, r.route_note));

        // selected provider key + pool state — rendered even when no attempt
        // was made, which is the case when the key is cooling or disabled
        const pool = r.pool || [];
        const keyLine = h("div", { class: "pg-keyline" },
          h("span", { class: "small muted" }, "Provider key"));
        if (r.selected_key) {
          const k = r.selected_key;
          keyLine.append(
            h("span", { class: "chip" }, (k.provider ? k.provider + " · " : "") + (k.name || "#" + k.id)),
            FG.badge(keyStateText(k), k.available ? "success" : "warning"),
            h("span", { class: "small faint" }, "pinned"));
        } else if (last) {
          keyLine.append(h("span", { class: "chip" },
            "auto → " + (last.key_name || "#" + last.key_id) + (last.provider ? " · " + last.provider : "")));
        } else {
          keyLine.append(h("span", { class: "chip" }, "auto — no key was picked"));
        }
        if (pool.length) {
          keyLine.append(h("div", { class: "pg-poolline mono" },
            pool.map((s) =>
              s.provider + "/" + s.model + ": " + s.keys_active + " active" +
              (s.keys_cooling ? " · " + s.keys_cooling + " cooling" : "") +
              (s.keys_rate_limited ? " · " + s.keys_rate_limited + " rate-limited" : "") +
              (s.keys_disabled ? " · " + s.keys_disabled + " disabled" : "") +
              (s.unavailable ? " · " + s.unavailable : "")).join("   ·   ")));
        }
        parts.push(keyLine);

        // when nothing reached the provider, say why
        if (!attempts.length) {
          let why = "";
          if (r.selected_key && !r.selected_key.available) {
            why = "No request reached the provider — the selected key is " + keyStateText(r.selected_key) + ".";
          } else if (pool.length && pool.every((s) => s.keys_active === 0)) {
            why = "No request reached the provider — every key in the serving combo's pools is cooling, disabled, or rate-limited.";
          } else if (pool.some((s) => s.unavailable)) {
            why = "No request reached the provider — " + pool.map((s) => s.unavailable).filter(Boolean).join("; ") + ".";
          }
          if (why) parts.push(h("div", { class: "error-text", style: { margin: "10px 0 0" } }, why));
        }

        if (reply.node.childElementCount) parts.push(reply.node);
        if (!r.ok && (errorMessage || last?.err)) {
          parts.push(h("div", { class: "error-text" }, errorMessage || last.err));
        }

        // per-attempt raw upstream traffic
        for (let i = 0; i < attempts.length; i++) {
          const a = attempts[i];
          const head = h("div", { class: "pg-attempt-head" },
            h("span", { class: "small mono", style: { fontWeight: "700" } }, "Attempt " + (i + 1)),
            h("span", { class: "small", style: { fontWeight: "600" } }, a.provider),
            FG.protocolChip(a.protocol),
            h("span", { class: "mono small muted" }, a.model),
            h("span", { class: "small muted mono" }, "key #" + a.key_id + (a.key_name ? " " + a.key_name : "")),
            a.proxy_name ? h("span", { class: "chip" }, "Proxy · " + a.proxy_name) : null,
            FG.badge(String(a.status), a.status >= 200 && a.status < 400 ? "success" : a.status === 0 ? "" : "error", false),
            a.ttfb_ms > 0 || a.total_ms > 0 ? h("span", { class: "small faint mono" }, a.ttfb_ms + " / " + a.total_ms + " ms") : null);
          const body = [
            codeBlock("Raw request — POST " + a.url, a.request_body),
            a.response_body ? codeBlock("Raw output" + (a.truncated ? " (capped at 64 KB)" : ""), a.response_body) : null,
            a.err && a !== last ? h("div", { class: "error-text", style: { margin: "8px 12px" } }, a.err) : null,
          ];
          parts.push(h("div", { class: "pg-attempt" }, head, ...body));
        }

        if (attempts.length > 1) {
          parts.push(h("p", { class: "small muted", style: { margin: "10px 0 0" } },
            "The combo failed over: " + attempts.length + " upstream attempts were made."));
        }

        // the gateway-level exchange (what a client app sends and receives)
        parts.push(h("div", { class: "pg-attempt" },
          h("div", { class: "pg-attempt-head" },
            h("span", { class: "small mono", style: { fontWeight: "700" } }, "Gateway exchange"),
            h("span", { class: "small muted" }, "POST /v1/chat/completions · " + (r.endpoint_key_name || "API key")),
            h("span", { class: "small faint mono" }, "resolved via " + (r.resolved_combo || "?"))),
          codeBlock("Request the gateway received (Authorization header redacted server-side)", r.client_request),
          codeBlock("Response the gateway returned" + (r.content_type ? " · " + r.content_type : "") + (r.truncated ? " (capped at 64 KB)" : ""), r.response_body)));

        resultEl.append(...parts);
      };

      comboSel.addEventListener("change", syncProviderKeys);

      content.append(
        h("div", { class: "page-head" },
          h("div", null, h("h1", null, "Playground"), h("p", null, FG.pages.playground.sub))),
        h("div", { class: "pg-grid" },
          h("div", { class: "card", style: { padding: "16px" } },
            h("div", { class: "card-title" }, h("h3", null, "Chat"),
              h("label", { class: "pg-stream" }, "Stream", streamIn)),
            FG.field("Combo", comboSel, "The route to exercise. The request asks for the combo's served model."),
            FG.field("Provider key", provSel, "Pin one upstream key for a deterministic test, or let the combo strategy pick."),
            FG.field("API key", keySel, "The client key the request authenticates with — limits, quota and allowlist all apply."),
            FG.field("Message", msgIn, "Sent as one user message. Empty defaults to \"Hello\"."),
            FG.field("Max output tokens", maxTokensIn, "Clear to use the provider default."),
            errEl,
            h("div", { class: "form-row", style: { marginBottom: "8px" } }, sendBtn, stopBtn),
            h("div", { class: "hint" },
              "Each request uses provider quota and counts toward this API key’s limits.")),
          h("div", { class: "card", style: { padding: "16px" } },
            h("div", { class: "card-title" }, h("h3", null, "Round trip"), h("div", { class: "side" }, latEl)),
            resultEl)));
      resultEl.append(FG.empty(null, "Nothing yet",
        "Send a message to see the raw request, the raw output, and the latency to the provider."));
      await load();
      if (gen !== FG.renderGen) return;
    },
  };
})();
