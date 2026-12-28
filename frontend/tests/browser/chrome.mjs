/**
 * A small driver for Chrome over its DevTools protocol, so that the browser tests need no library.
 * Run with `npm run test:browser` against a running console and control plane:
 *   CONSOLE_URL    where the console is served (without it the tests are skipped)
 *   CONSOLE_TOKEN  an access token of an administrator, as the sign-in route gives it
 *   CONSOLE_CHROME the Chrome or Chromium program, when it is not found by itself
 *   CONSOLE_SHOTS  a folder for pictures of the screens (optional)
 */
import { spawn } from "node:child_process";
import { existsSync, mkdirSync, mkdtempSync, readFileSync, rmSync, writeFileSync } from "node:fs";
import { tmpdir } from "node:os";
import { join } from "node:path";

export const BASE = process.env.CONSOLE_URL?.replace(/\/$/, "");
export const TOKEN = process.env.CONSOLE_TOKEN ?? "";
export const SKIP = BASE && TOKEN ? false : "set CONSOLE_URL and CONSOLE_TOKEN to run against a real console";

export const DESKTOP = { width: 1280, height: 860, mobile: false };
export const PHONE = { width: 375, height: 812, mobile: true };

const CHROMES = [
  process.env.CONSOLE_CHROME,
  "/Applications/Google Chrome.app/Contents/MacOS/Google Chrome",
  "/usr/bin/google-chrome",
  "/usr/bin/chromium",
  "/usr/bin/chromium-browser",
];

const sleep = (ms) => new Promise((resolve) => setTimeout(resolve, ms));

async function until(what, test, timeout = 15_000) {
  const end = Date.now() + timeout;
  for (;;) {
    const found = await test();
    if (found) return found;
    if (Date.now() > end) throw new Error(`Timed out waiting for ${what}`);
    await sleep(100);
  }
}

export async function launch() {
  const program = CHROMES.find((path) => path && existsSync(path));
  if (!program) throw new Error("No Chrome found. Set CONSOLE_CHROME.");
  const profile = mkdtempSync(join(tmpdir(), "console-test-"));
  const child = spawn(
    program,
    ["--headless=new", "--remote-debugging-port=0", `--user-data-dir=${profile}`, "--no-first-run", "--no-default-browser-check", "--disable-background-networking", "about:blank"],
    { stdio: "ignore" },
  );
  const portFile = join(profile, "DevToolsActivePort");
  const [port, path] = await until("Chrome to start", () => existsSync(portFile) && readFileSync(portFile, "utf8").trim().split("\n"));
  const socket = new WebSocket(`ws://127.0.0.1:${port}${path}`);
  await new Promise((resolve, reject) => {
    socket.addEventListener("open", resolve, { once: true });
    socket.addEventListener("error", reject, { once: true });
  });

  let last = 0;
  const waiting = new Map();
  const pages = new Map();
  socket.addEventListener("message", (event) => {
    const message = JSON.parse(event.data);
    if (message.id) {
      const call = waiting.get(message.id);
      waiting.delete(message.id);
      if (message.error) call?.reject(new Error(`${call.method}: ${message.error.message}`));
      else call?.resolve(message.result);
    } else pages.get(message.sessionId)?.(message.method, message.params);
  });
  const send = (method, params = {}, sessionId) =>
    new Promise((resolve, reject) => {
      waiting.set(++last, { resolve, reject, method });
      socket.send(JSON.stringify({ id: last, method, params, sessionId }));
    });

  return {
    newPage: (options) => newPage(send, pages, options),
    async close() {
      socket.close();
      const gone = new Promise((resolve) => child.once("exit", resolve));
      child.kill();
      await gone;
      rmSync(profile, { recursive: true, force: true, maxRetries: 5 });
    },
  };
}

/** One tab, signed in, with everything it complains about written down. */
async function newPage(send, pages, { theme = "dark", size = DESKTOP } = {}) {
  // A context of its own: the theme and the sign-in of one tab do not leak into another.
  const { browserContextId } = await send("Target.createBrowserContext");
  const { targetId } = await send("Target.createTarget", { url: "about:blank", browserContextId });
  const { sessionId } = await send("Target.attachToTarget", { targetId, flatten: true });
  const call = (method, params) => send(method, params, sessionId);
  // A click on an export button must not leave a file behind.
  await send("Browser.setDownloadBehavior", { behavior: "deny", browserContextId });
  const problems = [];
  const inFlight = new Map();
  let quietSince = Date.now();
  let spared = null;

  pages.set(sessionId, (method, params) => {
    if (method === "Fetch.requestPaused") {
      const { requestId, request } = params;
      const answer = spared(request)
        ? call("Fetch.continueRequest", { requestId })
        : call("Fetch.fulfillRequest", {
            requestId,
            responseCode: 500,
            responseHeaders: [{ name: "content-type", value: "application/json" }],
            body: Buffer.from(JSON.stringify({ detail: "Broken for this test" })).toString("base64"),
          });
      answer.catch(() => {}); // the screen may have moved on
    } else if (method === "Page.frameNavigated" && !params.frame.parentId) {
      // A new document: what the old one still waited for will never be reported.
      inFlight.clear();
    } else if (method === "Runtime.exceptionThrown") {
      problems.push(`error: ${params.exceptionDetails.exception?.description ?? params.exceptionDetails.text}`.slice(0, 300));
    } else if (method === "Runtime.consoleAPICalled" && ["error", "warning", "assert"].includes(params.type)) {
      problems.push(`console ${params.type}: ${params.args.map((a) => a.value ?? a.description ?? "").join(" ")}`.slice(0, 300));
    } else if (method === "Network.requestWillBeSent" && !params.request.url.startsWith("data:") && params.type !== "EventSource") {
      inFlight.set(params.requestId, params.request.url.replace(BASE, ""));
    } else if (method === "Network.loadingFinished" || method === "Network.loadingFailed") {
      inFlight.delete(params.requestId);
      quietSince = Date.now();
    } else if (method === "Network.responseReceived" && params.response.status >= 400) {
      problems.push(`${params.response.status} ${params.response.url.replace(BASE, "")}`);
    }
  });

  await call("Page.enable");
  await call("Runtime.enable");
  await call("Network.enable");
  await call("Page.addScriptToEvaluateOnNewDocument", {
    // Only the console itself gets the token.
    source: `if (location.origin === ${JSON.stringify(new URL(BASE).origin)}) {
      localStorage.setItem("auth_token", ${JSON.stringify(TOKEN)});
      localStorage.setItem("fusion-theme", ${JSON.stringify(theme)});
    }`,
  });

  const evaluate = async (expression) => {
    const { result, exceptionDetails } = await call("Runtime.evaluate", { expression, returnByValue: true, awaitPromise: true });
    if (exceptionDetails) throw new Error(exceptionDetails.exception?.description ?? exceptionDetails.text);
    return result.value;
  };

  const page = {
    problems,
    evaluate,
    /** From now on the server fails every request except those for which `except` is true. */
    async breakServer(except) {
      spared = except;
      await call("Fetch.enable", { patterns: [{ urlPattern: "*/api/v1/*" }] });
    },
    /** Addresses that have not answered. */
    pending: () => [...inFlight.values()].join(" "),
    resize: ({ width, height, mobile }) => call("Emulation.setDeviceMetricsOverride", { width, height, deviceScaleFactor: 1, mobile }),
    /** Every request has answered and nothing new was asked for a moment. */
    async settled() {
      await sleep(150);
      await until("the screen to be quiet", () => inFlight.size === 0 && Date.now() - quietSince > 400, 20_000).catch(() => {});
      await until("the loading marks to go", () => evaluate(`!document.querySelector('main .animate-pulse, main [aria-busy="true"]')`), 8_000).catch(
        () => problems.push("still loading after 8 seconds"),
      );
    },
    async open(path) {
      problems.length = 0;
      inFlight.clear();
      await call("Page.navigate", { url: `${BASE}${path}` });
      await until("the screen", () => evaluate(`!!document.querySelector("main h1, form h1, h1")`)).catch(() => problems.push("no heading"));
      await page.settled();
    },
    text: (selector = "main") => evaluate(`document.querySelector(${JSON.stringify(selector)})?.innerText ?? ""`),
    waitForText: (text, timeout) => until(`the words "${text}"`, () => evaluate(`document.body.innerText.includes(${JSON.stringify(text)})`), timeout),
    has: (name, { within = "body" } = {}) => evaluate(`!!(${findControl})(${JSON.stringify(within)}, ${JSON.stringify(name)})`),
    /** Clicks what a person would: the visible control with this name. */
    async click(name, { within = "body" } = {}) {
      await until(`a control named "${name}"`, () => evaluate(`(() => { const el = (${findControl})(${JSON.stringify(within)}, ${JSON.stringify(name)}); if (!el) return false; el.scrollIntoView({ block: "center" }); return true; })()`));
      const { x, y } = await evaluate(`(() => { const r = (${findControl})(${JSON.stringify(within)}, ${JSON.stringify(name)}).getBoundingClientRect(); return { x: r.x + r.width / 2, y: r.y + r.height / 2 }; })()`);
      for (const type of ["mousePressed", "mouseReleased"]) await call("Input.dispatchMouseEvent", { type, x, y, button: "left", clickCount: 1 });
      await page.settled();
    },
    /** Types into the field with this label. */
    async fill(label, value) {
      const found = await evaluate(`(() => {
        const label = [...document.querySelectorAll("label")].find((l) => l.textContent.replace(/[*]|Optional/g, "").trim() === ${JSON.stringify(label)});
        const field = label?.control ?? document.querySelector('[aria-label=' + CSS.escape(${JSON.stringify(label)}) + ']');
        if (!field) return false;
        field.focus();
        field.select?.();
        return true;
      })()`);
      if (!found) throw new Error(`No field with the label "${label}"`);
      await call("Input.insertText", { text: value });
    },
    async press(key) {
      const code = { Tab: 9, Enter: 13, Escape: 27 }[key];
      for (const type of ["keyDown", "keyUp"]) await call("Input.dispatchKeyEvent", { type, key, code: key, windowsVirtualKeyCode: code, text: type === "keyDown" && key === "Enter" ? "\r" : undefined });
    },
    async picture(name) {
      if (!process.env.CONSOLE_SHOTS) return;
      mkdirSync(process.env.CONSOLE_SHOTS, { recursive: true });
      await page.saveAs(join(process.env.CONSOLE_SHOTS, `${name}.jpg`));
    },
    async saveAs(file) {
      const { data } = await call("Page.captureScreenshot", { format: "jpeg", quality: 60 });
      writeFileSync(file, Buffer.from(data, "base64"));
    },
    /** Any address, without waiting for the console. */
    async go(url) {
      await call("Page.navigate", { url });
      await until("the page", () => evaluate(`document.readyState === "complete" && [...document.images].every((i) => i.complete)`));
    },
    close: () => send("Target.disposeBrowserContext", { browserContextId }),
  };
  await page.resize(size);
  return page;
}

const findControl = `(within, name) => {
  const controls = [...document.querySelectorAll(within + ' :is(button, a[href], [role="button"], [role="tab"], [role="menuitem"], [role="option"], [role="radio"], input[type="checkbox"])')];
  const named = (el) => (el.getAttribute("aria-label") ?? el.innerText ?? "").trim();
  const shown = controls.filter((el) => el.getClientRects().length && !el.disabled);
  return shown.find((el) => named(el) === name) ?? shown.find((el) => named(el).startsWith(name));
}`;
