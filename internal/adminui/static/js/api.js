/* api.js — fetch wrapper + session state. All requests are same-origin
   with cookies; a 401 anywhere drops the session and returns to login. */
window.FG = window.FG || {};

FG.api = (() => {
  let onUnauthorized = () => {};

  async function request(method, path, body) {
    const opts = { method, headers: {}, credentials: "same-origin" };
    if (body !== undefined) {
      opts.headers["Content-Type"] = "application/json";
      opts.body = JSON.stringify(body);
    }
    const res = await fetch("/admin/api" + path, opts);
    if (res.status === 401) {
      FG.session.authed = false;
      onUnauthorized();
      throw new ApiError(401, "unauthorized");
    }
    if (!res.ok) {
      let msg = res.status + " " + res.statusText;
      try {
        const j = await res.json();
        if (j && j.error) msg = typeof j.error === "string" ? j.error : JSON.stringify(j.error);
      } catch (_) { /* non-JSON error body */ }
      throw new ApiError(res.status, msg);
    }
    const text = await res.text();
    return text ? JSON.parse(text) : null;
  }

  class ApiError extends Error {
    constructor(status, msg) { super(msg); this.status = status; }
  }

  return {
    setUnauthorizedHandler(fn) { onUnauthorized = fn; },
    get: (p) => request("GET", p),
    post: (p, b) => request("POST", p, b ?? {}),
    put: (p, b) => request("PUT", p, b),
    del: (p) => request("DELETE", p),
  };
})();

FG.session = {
  authed: sessionStorage.getItem("fg_authed") === "1",
  setAuthed(v) {
    this.authed = v;
    if (v) sessionStorage.setItem("fg_authed", "1");
    else sessionStorage.removeItem("fg_authed");
  },
};
