/* Runnable request examples for client-facing API keys. */
(() => {
  const { h } = FG;
  const baseURL = window.location.origin + "/v1";
  const quote = JSON.stringify;
  const shellQuote = (s) => "'" + s.replaceAll("'", "'\\''") + "'";

  function snippet(language, protocol, model, secret) {
    const anthropic = protocol === "anthropic";
    const url = baseURL + (anthropic ? "/messages" : "/chat/completions");
    const data = { model, messages: [{ role: "user", content: "Hello!" }] };
    if (anthropic) data.max_tokens = 256;
    const body = JSON.stringify(data, null, 2);
    const header = anthropic ? "x-api-key" : "Authorization";
    const prefix = anthropic ? "" : "Bearer ";

    if (language === "curl") {
      const auth = secret ? shellQuote(header + ": " + prefix + secret)
        : '"' + header + ": " + prefix + '${FASTGATEWAY_API_KEY:?Set FASTGATEWAY_API_KEY first}"';
      const args = [
        "curl -sS -X POST " + shellQuote(url),
        "-H " + shellQuote("Content-Type: application/json"),
        "-H " + auth,
      ];
      if (anthropic) args.push("-H 'anthropic-version: 2023-06-01'");
      args.push("--data-binary " + shellQuote(body));
      return args.join(" \\\n  ");
    }
    if (language === "python") {
      return [
        "import json",
        ...(!secret ? ["import os"] : []),
        "from urllib.request import Request, urlopen", "",
        "api_key = " + (secret ? quote(secret) : 'os.environ["FASTGATEWAY_API_KEY"]'),
        "payload = " + body, "",
        "request = Request(",
        "    " + quote(url) + ",",
        '    data=json.dumps(payload).encode("utf-8"),',
        "    headers={",
        '        "Content-Type": "application/json",',
        "        " + quote(header) + ": " + (prefix ? '"Bearer " + api_key' : "api_key") + ",",
        ...(anthropic ? ['        "anthropic-version": "2023-06-01",'] : []),
        "    },", ")",
        "with urlopen(request) as response:",
        "    print(json.dumps(json.load(response), indent=2, ensure_ascii=False))",
      ].join("\n");
    }
    return [
      "const apiKey = " + (secret ? quote(secret) : "process.env.FASTGATEWAY_API_KEY") + ";",
      ...(!secret ? ['if (!apiKey) throw new Error("Set FASTGATEWAY_API_KEY first");'] : []),
      "const payload = " + body + ";", "",
      "async function main() {",
      "  const response = await fetch(" + quote(url) + ", {",
      '    method: "POST",',
      "    headers: {",
      '      "Content-Type": "application/json",',
      "      " + quote(header) + ": " + (prefix ? '"Bearer " + apiKey' : "apiKey") + ",",
      ...(anthropic ? ['      "anthropic-version": "2023-06-01",'] : []),
      "    },",
      "    body: JSON.stringify(payload),",
      "  });",
      "  if (!response.ok) throw new Error(await response.text());",
      "  console.log(JSON.stringify(await response.json(), null, 2));",
      "}", "",
      "main().catch((error) => { console.error(error.message); process.exitCode = 1; });",
    ].join("\n");
  }

  FG.requestExamples = () => {
    const secrets = new Map();
    let preferredKey = "";
    let modelRequest = 0;
    let language = "curl";

    const select = (id) => h("select", { class: "select", id });
    const option = (value, label) => h("option", { value }, label);
    const field = (label, control) => h("div", { class: "field tight" },
      h("label", { for: control.id }, label), control);
    const keys = select("example-key");
    const models = select("example-model");
    keys.append(option("", "Loading API keys…"));
    models.append(option("", "Loading models…"));
    keys.disabled = models.disabled = true;
    const protocol = select("example-format");
    protocol.append(option("openai", "OpenAI Chat Completions"), option("anthropic", "Anthropic Messages"));

    const code = h("code");
    const preview = h("pre", { class: "example-code", tabindex: "0", "aria-label": "Code preview" }, code);
    const copy = h("button", { class: "btn primary sm", type: "button", disabled: true, onclick: () => {
      if (models.value && keys.value) FG.copy(snippet(language, protocol.value, models.value, secrets.get(keys.value)), copy);
    } }, FG.icons.copy(), " Copy code");
    const copyBase = h("button", { class: "btn ghost sm", type: "button", onclick: () => FG.copy(baseURL, copyBase) },
      FG.icons.copy(), " Copy base URL");
    const note = h("span", { class: "small muted" });
    const saved = h("input", { class: "input mono", type: "password", autocomplete: "off",
      "aria-label": "Saved API key", placeholder: "Paste the full API key" });
    const error = FG.formError();
    error.setAttribute("role", "alert");
    const verify = h("button", { class: "btn sm", type: "submit" }, "Use key");
    const paste = h("button", { class: "btn ghost sm", type: "button", onclick: () => {
      form.classList.toggle("hidden");
      if (form.classList.contains("hidden")) resetInput();
      else saved.focus();
    } }, "Enter saved key");

    let verification = 0;
    function resetInput() {
      verification++;
      saved.value = "";
      verify.disabled = false;
      form.classList.add("hidden");
      error.hide();
    }
    const form = h("form", { class: "example-key-form hidden", onsubmit: async (event) => {
      event.preventDefault();
      const id = keys.value;
      const raw = saved.value.trim();
      if (!raw) { error.show("Paste the saved key first."); return; }
      const version = ++verification;
      verify.disabled = true;
      error.hide();
      try {
        const result = await FG.api.post("/endpoint-keys/" + id + "/verify", { key: raw });
        if (version !== verification) return;
        if (!result.matches) { error.show("This value does not match the selected API key."); return; }
        secrets.set(id, raw);
        resetInput();
        renderCode();
      } catch (ex) {
        if (version === verification) error.show(ex.message);
      } finally {
        if (version === verification) verify.disabled = false;
      }
    } }, h("div", { class: "form-row" }, saved, verify), error);

    const languages = [["curl", "cURL"], ["python", "Python 3"], ["node", "Node.js 18+"]];
    const buttons = languages.map(([value, label]) => h("button", {
      class: "btn ghost sm", type: "button", onclick: () => { language = value; renderCode(); },
    }, label));
    function renderCode() {
      const id = keys.value;
      const hasSecret = secrets.has(id);
      paste.hidden = !id || hasSecret;
      note.textContent = !id ? "" : hasSecret
        ? "Copy code includes the full key. The preview masks it."
        : "Set FASTGATEWAY_API_KEY in your environment or enter the saved key to include it in the copy.";
      buttons.forEach((btn, i) => btn.setAttribute("aria-pressed", String(language === languages[i][0])));
      copy.disabled = !models.value || !id;
      code.textContent = copy.disabled ? models.options[0]?.textContent || "Loading models…"
        : snippet(language, protocol.value, models.value, hasSecret ? "fg-••••••••" : null);
    }
    async function loadModels() {
      const request = ++modelRequest;
      const id = keys.value;
      const previous = models.value;
      resetInput();
      models.replaceChildren(option("", id ? "Loading models…" : "Create or enable an API key to get started."));
      models.disabled = true;
      renderCode();
      if (!id) return;
      try {
        const names = await FG.api.get("/endpoint-keys/" + id + "/example-models");
        if (request !== modelRequest) return;
        models.replaceChildren(...names.map((name) => option(name, name)));
        if (names.includes(previous)) models.value = previous;
        if (!names.length) models.append(option("", "No routable models. Check the key and its combos."));
        models.disabled = names.length === 0;
      } catch (ex) {
        if (request !== modelRequest) return;
        models.replaceChildren(option("", "Could not load models. " + ex.message));
      }
      renderCode();
    }
    keys.addEventListener("change", loadModels);
    models.addEventListener("change", renderCode);
    protocol.addEventListener("change", renderCode);
    const element = h("section", { class: "card request-examples", "aria-label": "Request examples" },
      h("div", { class: "card-title" }, h("h2", null, "Request examples"),
        h("div", { class: "side" }, h("code", { class: "example-base" }, baseURL), copyBase)),
      h("div", { class: "grid3" }, field("API key", keys), field("Model", models), field("API format", protocol)),
      h("div", { class: "example-auth" }, note, paste), form,
      h("div", { class: "example-bar" },
        h("div", { class: "example-languages", role: "group", "aria-label": "Example language" }, buttons), copy),
      preview);
    renderCode();
    return {
      element,
      useCreated(id, raw) {
        preferredKey = String(id);
        secrets.set(preferredKey, raw);
      },
      update(list) {
        const active = list.filter((k) => k.enabled);
        const ids = new Set(active.map((k) => String(k.id)));
        for (const id of secrets.keys()) if (!ids.has(id)) secrets.delete(id);
        const selected = preferredKey || keys.value;
        preferredKey = "";
        keys.replaceChildren(...active.map((k) => option(k.id, k.name + " · " + k.key_prefix + "…")));
        if (!active.length) keys.append(option("", "No active API keys"));
        if (ids.has(selected)) keys.value = selected;
        keys.disabled = !active.length;
        return loadModels();
      },
    };
  };
})();
