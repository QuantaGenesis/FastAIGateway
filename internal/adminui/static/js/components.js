/* components.js — tiny DOM library + shared components (no framework).
   h(tag, props, ...children); everything else is components. */
window.FG = window.FG || {};

FG.h = (tag, props, ...children) => {
  const el = document.createElement(tag);
  if (props) {
    for (const [k, v] of Object.entries(props)) {
      if (v == null || v === false) continue;
      if (k === "class") el.className = v;
      else if (k === "style" && typeof v === "object") Object.assign(el.style, v);
      else if (k.startsWith("on") && typeof v === "function") el.addEventListener(k.slice(2).toLowerCase(), v);
      else if (k === "value") el.value = v;
      else if (k === "checked") el.checked = !!v;
      else if (k === "disabled") el.disabled = !!v;
      else if (k === "dataset") Object.assign(el.dataset, v);
      else el.setAttribute(k, v);
    }
  }
  for (const c of children.flat(Infinity)) {
    if (c == null || c === false) continue;
    el.append(c.nodeType ? c : document.createTextNode(c));
  }
  return el;
};

(() => {
  const { h } = FG;

  /* ---------- icons (inline SVG, 15px, stroke) ---------- */
  const icon = (d, extra, size) => {
    const svg = document.createElementNS("http://www.w3.org/2000/svg", "svg");
    const sz = String(size || 15);
    svg.setAttribute("viewBox", "0 0 24 24");
    svg.setAttribute("width", sz); svg.setAttribute("height", sz);
    svg.setAttribute("fill", "none"); svg.setAttribute("stroke", "currentColor");
    svg.setAttribute("stroke-width", "1.9"); svg.setAttribute("stroke-linecap", "round");
    svg.setAttribute("stroke-linejoin", "round");
    const p = document.createElementNS("http://www.w3.org/2000/svg", "path");
    p.setAttribute("d", d);
    svg.append(p);
    if (extra) for (const e of extra) {
      const pe = document.createElementNS("http://www.w3.org/2000/svg", "path");
      pe.setAttribute("d", e); svg.append(pe);
    }
    return svg;
  };
  const mk = (d, extra, size) => () => icon(d, extra, size);
  FG.icons = {
    logo: mk("M13 2L3 14h9l-1 8 10-12h-9l1-8z", null, 17),
    dashboard: mk("M3 12h7M3 6h13M3 18h10", ["M17 15l3 3-3 3"]),
    providers: mk("M12 2 3 7v10l9 5 9-5V7z", ["M3 7l9 5 9-5", "M12 12v10"]),
    combos: mk("M4 6h7M4 12h13M4 18h7", ["M15 4l4 2-4 2", "M17 10l4 2-4 2"]),
    proxies: mk("M12 22a10 10 0 1 0 0-20 10 10 0 0 0 0 20z", ["M2 12h20", "M12 2a15.3 15.3 0 0 1 4 10 15.3 15.3 0 0 1-4 10 15.3 15.3 0 0 1-4-10 15.3 15.3 0 0 1 4-10z"]),
    keys: mk("M14 10a4 4 0 1 0-4 4c.6 0 1.2-.1 1.7-.4L14 16l2-2 2 2 3-3-3-3"),
    health: mk("M3 12h4l3 8 4-16 3 8h4"),
    logout: mk("M9 21H5a2 2 0 0 1-2-2V5a2 2 0 0 1 2-2h4", ["M16 17l5-5-5-5", "M21 12H9"]),
    plus: mk("M12 5v14M5 12h14"),
    trash: mk("M3 6h18", ["M8 6V4a1 1 0 0 1 1-1h6a1 1 0 0 1 1 1v2", "M19 6l-1 14a2 2 0 0 1-2 2H8a2 2 0 0 1-2-2L5 6"]),
    copy: mk("M8 8h12v12H8z", ["M16 8V4H4v12h4"]),
    check: mk("M20 6 9 17l-5-5"),
    x: mk("M18 6 6 18M6 6l12 12"),
    refresh: mk("M21 12a9 9 0 1 1-3-6.7", ["M21 3v6h-6"]),
    edit: mk("M17 3a2.8 2.8 0 1 1 4 4L7.5 20.5 2 22l1.5-5.5z"),
    clock: mk("M12 22a10 10 0 1 0 0-20 10 10 0 0 0 0 20z", ["M12 6v6l4 2"]),
    arrowUp: mk("M12 19V5", ["M5 12l7-7 7 7"]),
    arrowDown: mk("M12 5v14", ["M19 12l-7 7-7-7"]),
    play: mk("M6 4l14 8-14 8z"),
    lock: mk("M5 11h14v10H5z", ["M8 11V7a4 4 0 0 1 8 0v4"]),
    eye: mk("M2 12s3.5-7 10-7 10 7 10 7-3.5 7-10 7-10-7-10-7z", ["M12 15a3 3 0 1 0 0-6 3 3 0 0 0 0 6z"]),
    eyeOff: mk("M17.94 17.94A10.07 10.07 0 0 1 12 19c-7 0-10-7-10-7a18.45 18.45 0 0 1 5.06-5.94M9.9 4.24A9.12 9.12 0 0 1 12 4c7 0 10 7 10 7a18.5 18.5 0 0 1-2.16 3.19", ["M1 1l22 22", "M14.12 14.12a3 3 0 1 1-4.24-4.24"]),
    menu: mk("M3 6h18M3 12h18M3 18h18"),
    search: mk("M11 19a8 8 0 1 0 0-16 8 8 0 0 0 0 16z", ["M21 21l-4.35-4.35"]),
  };

  /* ---------- badge ---------- */
  FG.badge = (text, variant, withDot) =>
    h("span", { class: "badge " + (variant || "") },
      withDot !== false ? h("span", { class: "dot" }) : null, text);

  customElements.define("fg-cooldown", class extends HTMLElement {
    disconnectedCallback() { this.cleanup(); }
  });

  FG.cooldownBadge = () => {
    const b = h("fg-cooldown", { class: "badge cooldown hidden" });
    let timer = null;
    b.update = (remainMS, onExpire) => {
      if (timer) { clearInterval(timer); timer = null; }
      if (remainMS > 0) {
        b.classList.remove("hidden");
        const end = Date.now() + remainMS;
        const tick = () => {
          const s = Math.max(0, Math.ceil((end - Date.now()) / 1000));
          if (s <= 0) {
            clearInterval(timer); timer = null;
            b.textContent = "";
            b.classList.add("hidden");
            b.remove();
            if (onExpire) onExpire();
            return;
          }
          const m = Math.floor(s / 60);
          b.textContent = "";
          b.append(FG.icons.clock(), " cooling " + (m > 0 ? `${m}m ${String(s % 60).padStart(2, "0")}s` : `${s}s`));
        };
        timer = setInterval(tick, 1000);
        tick();
      } else {
        b.textContent = "";
        b.classList.add("hidden");
        b.remove();
      }
    };
    b.cleanup = () => { if (timer) clearInterval(timer); };
    return b;
  };

  /* ---------- protocol tag ---------- */
  FG.protocolChip = (proto) =>
    h("span", { class: "badge " + (proto === "anthropic" ? "anthropic" : "openai") },
      h("span", { class: "dot" }), proto);

  /* ---------- strategy badge colors ---------- */
  FG.strategyBadge = (name) => {
    const colors = {
      failover: "info",
      fill_first: "purple",
      round_robin: "success",
      weighted: "warning",
      random: "warning",
      least_used: "success",
      latency: "info",
      cost: "success",
      sticky: "purple",
    };
    return h("span", { class: "badge " + (colors[name] || "") }, h("span", { class: "dot" }), name);
  };

  FG.strategyDescriptions = {
    failover: "Try steps strictly in order; the first healthy one wins. Best for a cheap primary with a premium backup.",
    fill_first: "Send everything to the first step until its keys are exhausted or cooled, then spill to the next. Best for free quota.",
    round_robin: "Rotate evenly across steps. Best for identical mirrors.",
    weighted: "Random split proportional to step weights. Best for 70/30 traffic shaping.",
    random: "Uniform random pick across steps. Best for chaos testing or loosely spreading load.",
    least_used: "Prefer the step with the fewest completed requests. Best for uneven call sizes.",
    latency: "Power of two choices: sample two steps, pick the faster by measured TTFB. Best for speed without herd-stampede.",
    cost: "Prefer the cheapest step by $/1M tokens from its model catalog entry. Best for cost control.",
    sticky: "Pin one step per session (X-Session-ID header) with a TTL. Best for prompt-cache affinity.",
  };

  /* ---------- bulk selection bar (tables with checkboxes) ---------- */
  // opts: { selected: () => count, total: () => count of selectable rows,
  //         selectAll: () => void, clear: () => void,
  //         actions: () => [{label, cls, icon, title, disabled, onclick}] }
  // el.update() re-reads the callbacks, so pages call it after every
  // selection or data change.
  FG.selectionBar = (opts) => {
    const el = h("div", { class: "bulk-bar hidden" });
    el.update = () => {
      const n = opts.selected();
      if (!n) {
        el.classList.add("hidden");
        el.replaceChildren();
        return;
      }
      el.classList.remove("hidden");
      const total = opts.total();
      const actions = (opts.actions ? opts.actions() : []).map((a) => h("button", {
        class: "btn sm " + (a.cls || ""), type: "button",
        disabled: a.disabled ? true : null,
        title: a.title || "",
        onclick: a.onclick,
      }, a.icon ? a.icon() : null, a.icon ? " " + a.label : a.label));
      el.replaceChildren(
        h("span", { class: "bulk-count" }, n + " selected"),
        h("div", { class: "bulk-actions" },
          total > n
            ? h("button", { class: "btn ghost sm", type: "button", onclick: opts.selectAll }, "Select all " + total)
            : null,
          h("button", { class: "btn ghost sm", type: "button", onclick: opts.clear }, "Clear"),
          ...actions));
    };
    el.update();
    return el;
  };

  /* ---------- table checkbox helpers ---------- */
  // Row checkbox bound to a Set of ids; the header box gets checked /
  // indeterminate states for the rows currently shown.
  FG.rowCheck = (selected, id, onChange) => {
    const box = h("input", { type: "checkbox", checked: selected.has(id) ? true : null });
    box.addEventListener("change", () => {
      if (box.checked) selected.add(id);
      else selected.delete(id);
      if (onChange) onChange();
    });
    return box;
  };

  FG.headCheck = (rows, selected, onToggle) => {
    const box = h("input", { type: "checkbox" });
    box.addEventListener("change", () => {
      if (box.checked) rows.forEach((r) => selected.add(r.id));
      else rows.forEach((r) => selected.delete(r.id));
      onToggle();
    });
    box.sync = () => {
      const n = rows.filter((r) => selected.has(r.id)).length;
      box.checked = rows.length > 0 && n === rows.length;
      box.indeterminate = n > 0 && n < rows.length;
    };
    box.sync();
    return box;
  };

  /* ---------- modal ---------- */
  FG.modal = (title, bodyEl, footEl, opts) => {
    const root = document.getElementById("modal-root");
    const onKey = (e) => { if (e.key === "Escape") close(); };
    const close = () => {
      document.removeEventListener("keydown", onKey);
      overlay.remove();
      if (opts && opts.onClose) opts.onClose();
    };
    document.addEventListener("keydown", onKey);
    const overlay = h("div", { class: "modal-overlay", onclick: (e) => { if (e.target === overlay) close(); } },
      h("div", { class: "modal" + ((opts && opts.wide) ? " wide" : "") },
        h("div", { class: "modal-head" },
          h("h2", null, title),
          h("button", { class: "x-btn", type: "button", onclick: close }, FG.icons.x())),
        h("div", { class: "modal-body" }, bodyEl),
        footEl ? h("div", { class: "modal-foot" }, footEl.map((f) =>
          f && typeof f === "object" && f.stretch ? h("div", { class: "stretch" }) : f)) : null));
    root.append(overlay);
    return { close, overlay };
  };

  /* ---------- toast ---------- */
  FG.toast = (msg, variant) => {
    const host = document.getElementById("toasts");
    const t = h("div", { class: "toast " + (variant || "") }, msg);
    host.append(t);
    setTimeout(() => { t.style.opacity = "0"; t.style.transition = "opacity .3s"; }, 3200);
    setTimeout(() => t.remove(), 3600);
  };

  /* ---------- confirm ---------- */
  FG.confirm = (title, message, actionLabel) => new Promise((resolve) => {
    let modal;
    const done = (v) => { modal.close(); resolve(v); };
    modal = FG.modal(title,
      h("p", { class: "muted", style: { margin: "0" } }, message),
      [
        h("button", { class: "btn ghost", type: "button", onclick: () => done(false) }, "Cancel"),
        h("button", { class: "btn danger", type: "button", onclick: () => done(true) }, actionLabel || "Delete"),
      ]);
  });

  /* ---------- copy ---------- */
  const copyFeedback = new WeakMap();
  let latestCopy = 0;
  FG.copy = async (source, btn) => {
    const attempt = ++latestCopy;
    const deferred = typeof source === "function";
    const value = deferred ? Promise.resolve().then(source) : source;
    try {
      if (deferred && navigator.clipboard?.write && window.ClipboardItem) {
        // Safari requires initiating the clipboard write during the click.
        const blob = value.then(text => new Blob([text], { type: "text/plain" }));
        const write = async () => navigator.clipboard.write([new ClipboardItem({ "text/plain": blob })]);
        await Promise.all([blob, write()]);
      } else {
        const text = deferred ? await value : value;
        if (attempt !== latestCopy) return;
        await navigator.clipboard.writeText(text);
      }
    } catch (_) {
      let text;
      try { text = await value; }
      catch (ex) {
        if (attempt === latestCopy) FG.toast(ex.message, "error");
        return;
      }
      if (attempt !== latestCopy || (deferred && btn && !btn.isConnected)) return;
      const ta = h("textarea", { readonly: true, style: { position: "fixed", opacity: "0" } });
      const focused = document.activeElement;
      try {
        ta.value = text;
        document.body.append(ta);
        ta.select();
        if (!document.execCommand("copy")) throw new Error();
      } catch (_) {
        if (deferred) {
          const input = h("textarea", { class: "textarea mono", readonly: true, value: text, "aria-label": "Text to copy" });
          const modal = FG.modal("Copy to clipboard", input, [
            h("button", { class: "btn", type: "button", onclick: () => modal.close() }, "Done"),
          ]);
          input.focus();
          input.select();
        } else {
          FG.toast("Clipboard access failed. Allow copying in your browser and try again.", "error");
        }
        return;
      } finally {
        ta.remove();
        if (document.activeElement === document.body) focused?.focus({ preventScroll: true });
      }
    }
    if (btn) {
      const feedback = copyFeedback.get(btn) || { original: [...btn.childNodes] };
      clearTimeout(feedback.timer);
      btn.replaceChildren(FG.icons.check(), " Copied");
      feedback.timer = setTimeout(() => {
        btn.replaceChildren(...feedback.original);
        copyFeedback.delete(btn);
      }, 1400);
      copyFeedback.set(btn, feedback);
    }
  };

  /* ---------- form helpers ---------- */
  FG.field = (labelText, inputEl, hint, tight) =>
    h("div", { class: "field" + (tight ? " tight" : "") },
      labelText ? h("label", null, labelText) : null,
      inputEl,
      hint ? h("div", { class: "hint" }, hint) : null);

  FG.formError = () => {
    const el = h("div", { class: "error-text hidden" });
    el.show = (msg) => { el.textContent = msg; el.classList.remove("hidden"); };
    el.hide = () => el.classList.add("hidden");
    return el;
  };

  FG.withSpinner = (btn, busy, labelBusy) => {
    if (busy) {
      if (!btn.dataset.label) btn.dataset.label = btn.innerHTML;
      btn.disabled = true;
      btn.innerHTML = "";
      btn.append(h("span", { class: "spinner" }), " ", labelBusy || "Working…");
    } else {
      btn.disabled = false;
      if (btn.dataset.label) {
        btn.innerHTML = btn.dataset.label;
        delete btn.dataset.label;
      }
    }
  };

  FG.quotaBar = (used, total) => {
    if (!total) return h("span", { class: "faint small" }, "unlimited");
    const pct = Math.min(100, (used / total) * 100);
    const cls = pct >= 100 ? "full" : pct >= 80 ? "warn" : "";
    return h("div", { style: { display: "flex", alignItems: "center", gap: "8px", justifyContent: "flex-end" } },
      h("div", { class: "quota-bar", title: `${FG.fmt(used)} / ${FG.fmt(total)}` },
        h("div", { class: cls, style: { width: pct + "%" } })),
      h("span", { class: "small muted mono tabular" }, `${Math.floor(pct)}%`));
  };

  FG.fmt = (n) => {
    n = Number(n) || 0;
    if (n >= 1e9) return (n / 1e9).toFixed(1) + "B";
    if (n >= 1e6) return (n / 1e6).toFixed(1) + "M";
    if (n >= 1e3) return (n / 1e3).toFixed(1) + "k";
    return String(n);
  };

  FG.esc = (s) => String(s).replace(/[&<>"']/g, (c) => ({ "&": "&amp;", "<": "&lt;", ">": "&gt;", '"': "&quot;", "'": "&#39;" }[c]));

  FG.empty = (glyph, title, text, cta) =>
    h("div", { class: "empty" },
      glyph ? h("div", { class: "glyph" }, glyph) : null,
      h("h3", null, title),
      h("p", null, text),
      cta || null);

  FG.money = (v) => "$" + (Number(v) || 0).toFixed(v > 0 && v < 0.01 ? 5 : 3);

  FG.timeAgo = (ts) => {
    const s = Math.floor((Date.now() - ts) / 1000);
    if (s < 60) return "just now";
    if (s < 3600) return Math.floor(s / 60) + "m ago";
    if (s < 86400) return Math.floor(s / 3600) + "h ago";
    return Math.floor(s / 86400) + "d ago";
  };
})();
