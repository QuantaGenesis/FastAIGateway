/* app.js — hash router with auth guard + shell (sidebar/topbar). */
(() => {
  const { h, api } = FG;

  const NAV = [
    { route: "#/dashboard", label: "Dashboard", icon: "dashboard" },
    { route: "#/providers", label: "Providers", icon: "providers" },
    { route: "#/combos", label: "Combos", icon: "combos" },
    { route: "#/keys", label: "API Keys", icon: "keys" },
  ];

  const routes = [
    { pattern: /^#\/login$/, page: "login" },
    { pattern: /^#\/dashboard$/, page: "dashboard" },
    { pattern: /^#\/providers$/, page: "providers" },
    { pattern: /^#\/providers\/(\d+)$/, page: "providerDetail" },
    { pattern: /^#\/combos$/, page: "combos" },
    { pattern: /^#\/keys$/, page: "keys" },
  ];

  const shell = () => {
    const root = document.getElementById("root");
    root.innerHTML = "";
    const content = h("main", { class: "content" });
    const navEl = h("nav", { class: "sidebar" },
      h("div", { class: "brand" },
        h("div", { class: "brand-logo" }, "f"),
        h("span", { class: "brand-name" }, "fastgateway")),
      h("div", { class: "nav-section" }, "Manage"),
      ...NAV.map((n) => h("a", { class: "nav-item", dataset: { route: n.route }, href: n.route },
        FG.icons[n.icon](), n.label)),
      h("div", { class: "sidebar-foot" }, "single-binary gateway"));
    const titleEl = h("h1", null, "");
    const subEl = h("span", { class: "topbar-sub" }, "");
    const topbar = h("div", { class: "topbar" },
      h("div", { class: "topbar-title" }, titleEl, subEl),
      h("button", {
        class: "btn ghost sm", onclick: async () => {
          try { await api.post("/logout"); } catch (_) {}
          FG.session.setAuthed(false);
          location.hash = "#/login";
        },
      }, FG.icons.logout(), " Sign out"));
    root.append(h("div", { class: "shell" }, navEl, h("div", { class: "main" }, topbar, content)));
    return content;
  };

  let currentContent = null;

  const render = () => {
    FG.renderGen = (FG.renderGen || 0) + 1;
    const hash = location.hash || "#/dashboard";
    const authed = FG.session.authed;
    let match = null, pageName = null, params = [];
    for (const r of routes) {
      const m = hash.match(r.pattern);
      if (m) { match = r; pageName = r.page; params = m.slice(1); break; }
    }
    if (!match) { location.hash = "#/dashboard"; return; }

    // auth guard: every page except login requires a session
    if (!authed && pageName !== "login") { location.hash = "#/login"; return; }
    if (authed && pageName === "login") { location.hash = "#/dashboard"; return; }

    if (pageName === "login") {
      document.getElementById("root").innerHTML = "";
      document.getElementById("root").append(FG.pages.login.render());
      return;
    }

    const page = FG.pages[pageName];
    if (!page) { location.hash = "#/dashboard"; return; }

    if (!currentContent) currentContent = shell();
    document.querySelectorAll(".nav-item").forEach((el) =>
      el.classList.toggle("active", hash.startsWith(el.dataset.route)));

    const title = page.title || "fastgateway";
    const h1 = document.querySelector(".topbar-title h1");
    const sub = document.querySelector(".topbar-sub");
    if (h1) h1.textContent = title;
    if (sub) sub.textContent = page.sub || "";
    document.title = title + " · fastgateway";

    currentContent.innerHTML = "";
    page.render(currentContent, params);
  };

  FG.api.setUnauthorizedHandler(() => {
    if (location.hash !== "#/login") {
      location.hash = "#/login";
    }
  });

  window.addEventListener("hashchange", render);

  const boot = async () => {
    if (FG.session.authed) {
      // verify the session cookie is still valid server-side
      try { await api.get("/me"); } catch (_) { /* handler already redirected */ }
    }
    render();
    if (!location.hash) location.hash = FG.session.authed ? "#/dashboard" : "#/login";
  };
  boot();
})();
