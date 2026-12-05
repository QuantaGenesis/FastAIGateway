/* app.js — hash router with auth guard + shell (sidebar/topbar). */
(() => {
  const { h, api } = FG;

  const NAV = [
    { route: "#/dashboard", label: "Dashboard", icon: "dashboard" },
    { route: "#/providers", label: "Providers", icon: "providers" },
    { route: "#/proxies", label: "Proxies", icon: "proxies" },
    { route: "#/combos", label: "Combos", icon: "combos" },
    { route: "#/keys", label: "API Keys", icon: "keys" },
    { route: "#/playground", label: "Playground", icon: "play" },
  ];

  const routes = [
    { pattern: /^#\/login$/, page: "login" },
    { pattern: /^#\/dashboard$/, page: "dashboard" },
    { pattern: /^#\/providers$/, page: "providers" },
    { pattern: /^#\/providers\/(\d+)$/, page: "providerDetail" },
    { pattern: /^#\/proxies$/, page: "proxies" },
    { pattern: /^#\/combos$/, page: "combos" },
    { pattern: /^#\/keys$/, page: "keys" },
    { pattern: /^#\/playground$/, page: "playground" },
  ];

  let currentContent = null;
  let closeMobileNav = () => {};

  const shell = () => {
    const root = document.getElementById("root");
    root.innerHTML = "";
    const content = h("main", { class: "content" });
    const backdrop = h("div", { class: "sidebar-backdrop" });
    const navEl = h("nav", { class: "sidebar" },
      h("div", { class: "brand" },
        h("div", { class: "brand-logo" }, FG.icons.logo()),
        h("div", { class: "brand-meta" },
          h("span", { class: "brand-name" }, "Fast AI gateway"),
          h("span", { class: "brand-tag" }, "CONTROL PLANE"))),
      h("div", { class: "nav-wrap" },
        h("div", { class: "nav-section" }, "// NAVIGATION"),
        ...NAV.map((n) => h("a", {
          class: "nav-item",
          dataset: { route: n.route },
          href: n.route,
          onclick: () => closeMobileNav(),
        }, FG.icons[n.icon](), n.label))),
      h("div", { class: "sidebar-foot" },
        h("span", null, "STATUS: ONLINE"),
        h("span", { class: "pulse-dot" })));

    closeMobileNav = () => {
      navEl.classList.remove("open");
      backdrop.classList.remove("open");
    };
    backdrop.addEventListener("click", closeMobileNav);

    const menuBtn = h("button", {
      class: "btn ghost sm icon-only mobile-menu-btn",
      type: "button",
      title: "Menu",
      onclick: () => {
        const open = !navEl.classList.contains("open");
        navEl.classList.toggle("open", open);
        backdrop.classList.toggle("open", open);
      },
    }, FG.icons.menu());

    const titleEl = h("h1", null, "");
    const subEl = h("span", { class: "topbar-sub" }, "");
    const topbar = h("div", { class: "topbar" },
      h("div", { class: "topbar-left" },
        menuBtn,
        h("div", { class: "topbar-title" }, titleEl, subEl)),
      h("button", {
        class: "btn ghost sm", type: "button", onclick: async () => {
          try { await api.post("/logout"); } catch (_) {}
          FG.session.setAuthed(false);
          location.hash = "#/login";
        },
      }, FG.icons.logout(), " Sign out"));
    root.append(backdrop, h("div", { class: "shell" }, navEl, h("div", { class: "main" }, topbar, content)));
    return content;
  };

  const render = () => {
    FG.renderGen = (FG.renderGen || 0) + 1;
    if (FG._dashTimer) { clearInterval(FG._dashTimer); FG._dashTimer = null; }
    closeMobileNav();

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
      currentContent = null;
      document.title = "Sign in · Fast AI gateway";
      document.getElementById("root").innerHTML = "";
      document.getElementById("root").append(FG.pages.login.render());
      return;
    }

    const page = FG.pages[pageName];
    if (!page) { location.hash = "#/dashboard"; return; }

    if (!currentContent) currentContent = shell();
    document.querySelectorAll(".nav-item").forEach((el) =>
      el.classList.toggle("active", hash.startsWith(el.dataset.route)));

    const title = page.title || "Fast AI gateway";
    const h1 = document.querySelector(".topbar-title h1");
    const sub = document.querySelector(".topbar-sub");
    if (h1) h1.textContent = title;
    if (sub) sub.textContent = page.sub || "";
    document.title = title + " · Fast AI gateway";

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
