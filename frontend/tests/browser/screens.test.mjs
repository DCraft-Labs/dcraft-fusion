/** Every screen opens, at desktop and phone width, dark and light, without errors and with names on every control. */
import assert from "node:assert/strict";
import { after, before, test } from "node:test";
import { AUDIT } from "./audit.mjs";
import { DESKTOP, launch, PHONE, SKIP } from "./chrome.mjs";
import { addresses, get, send, UNKNOWN } from "./routes.mjs";

const LOOKS = [
  { name: "desktop-dark", size: DESKTOP, theme: "dark" },
  { name: "phone-light", size: PHONE, theme: "light" },
];

let browser;
let screens = [];
before(async () => {
  if (SKIP) return;
  browser = await launch();
  const all = await addresses();
  screens = process.env.CONSOLE_ONLY ? all.found.filter((s) => new RegExp(process.env.CONSOLE_ONLY).test(s)) : all.found;
  if (all.missing.length) console.log(`No record for: ${all.missing.join(" ")}`);
});
after(() => browser?.close());

for (const look of LOOKS) {
  test(`every screen, ${look.name}`, { skip: SKIP, timeout: 900_000 }, async () => {
    const page = await browser.newPage(look);
    const bad = [];
    for (const path of screens) {
      const from = Date.now();
      await page.open(path);
      if (process.env.CONSOLE_PROGRESS) process.stderr.write(`${look.name} ${path} ${Date.now() - from} ms ${page.pending()}\n`);
      const note = async (where) => {
        const found = [...page.problems.splice(0), ...(await page.evaluate(AUDIT))];
        if (found.length) bad.push(`${where}\n    ${found.join("\n    ")}`);
        await page.picture(`${look.name}${where.replace(/[0-9a-f]{8}-[0-9a-f-]{27}/g, "id").replace(/[^a-z0-9]+/gi, "-")}`);
      };
      await note(path);
      // The other tabs of the screen.
      const tabs = await page.evaluate(`[...document.querySelectorAll('main [role="tab"]')].map((t) => t.innerText.trim())`);
      for (const tab of tabs.slice(1)) {
        // A tab inside another tab is gone once the outer one changes.
        if (!(await page.has(tab, { within: "main" }))) continue;
        await page.click(tab, { within: "main" });
        await note(`${path} [${tab}]`);
      }
    }
    await page.close();
    assert.equal(bad.length, 0, `\n${bad.join("\n")}\n`);
  });
}

test("a record that is not there is said in words", { skip: SKIP, timeout: 300_000 }, async () => {
  const page = await browser.newPage(LOOKS[0]);
  const bad = [];
  for (const path of process.env.CONSOLE_ONLY ? UNKNOWN.filter((s) => new RegExp(process.env.CONSOLE_ONLY).test(s)) : UNKNOWN) {
    await page.open(path);
    const text = await page.text("main");
    const headed = await page.evaluate(`[...document.querySelectorAll("h1, h2, h3")].some((h) => h.getClientRects().length)`);
    const said = /not found|no longer|not exist|is not there|not copied|couldn.t|could not|nothing/i.test(text);
    const broke = page.problems.filter((p) => p.startsWith("error:") || /^5\d\d /.test(p));
    if (!headed || !said || broke.length) bad.push(`${path}: ${broke.join(" ") || text.replace(/\s+/g, " ").slice(0, 160) || "empty"}`);
  }
  await page.close();
  assert.equal(bad.length, 0, `\n${bad.join("\n")}\n`);
});

test("the built-in database forms say what to prepare", { skip: SKIP, timeout: 120_000 }, async () => {
  const page = await browser.newPage(LOOKS[0]);
  for (const name of ["PostgreSQL", "MySQL", "MongoDB"]) {
    await page.open("/sources/new");
    await page.click(name, { within: "main" });
    await page.click("Next", { within: "main" });
    await page.waitForText("Prepare this first");
    assert.deepEqual([...page.problems.splice(0), ...(await page.evaluate(AUDIT))], [], name);
    await page.picture(`form-${name}`);
  }
  await page.close();
});

test("the list of types can be searched", { skip: SKIP, timeout: 60_000 }, async () => {
  const page = await browser.newPage(LOOKS[1]);
  await page.open("/sources/new");
  await page.fill("Find a type", "sftp");
  await page.waitForText("Files on an SFTP server");
  assert.ok(!(await page.has("PostgreSQL", { within: "main" })));
  await page.fill("Find a type", "no such system");
  await page.waitForText("No type matches");
  await page.click("Show all types", { within: "main" });
  await page.waitForText("PostgreSQL");
  await page.picture("types-searched");
  await page.close();
});

test("a saved secret is not shown again", { skip: SKIP, timeout: 60_000 }, async () => {
  // Its own destination with a made-up password, deleted at the end.
  const made = await send("POST", "/connect/destinations", {
    name: `browser test ${Date.now()}`,
    connector_type: "clickhouse",
    settings: { host: "clickhouse.example.com", username: "reader", password: "made-up-value" },
  });
  try {
    assert.ok(!JSON.stringify(made).includes("made-up-value"), "the answer holds the password");
    const page = await browser.newPage(LOOKS[0]);
    for (const path of [`/destinations/${made.id}`, `/destinations/${made.id}/edit`]) {
      await page.open(path);
      await page.waitForText("Password");
      assert.ok(!(await page.evaluate("document.body.outerHTML")).includes("made-up-value"), path);
    }
    await page.waitForText("Saved. Leave it empty to keep it.");
    const typed = await page.evaluate(`[...document.querySelectorAll('input[type="password"]')].map((i) => i.value)`);
    assert.deepEqual(typed, [""]);
    await page.close();
  } finally {
    await send("DELETE", `/destinations/${made.id}`);
  }
});

const MODULE_SCREENS = { upkeep: "/upkeep", privacy: "/comparisons", cost: "/cost", access: "/ai-access", residency: "/residency" };

test("a module that is off says so and can be switched on", { skip: SKIP, timeout: 180_000 }, async () => {
  const page = await browser.newPage(LOOKS[0]);
  for (const { module, enabled, options } of await get("/platform/modules")) {
    if (!enabled || !MODULE_SCREENS[module]) continue;
    // The server replaces the options with what is sent.
    await send("PUT", `/platform/modules/${module}`, { enabled: false, options });
    try {
      await page.open(MODULE_SCREENS[module]);
      await page.waitForText("is switched off");
      assert.deepEqual([...page.problems.splice(0), ...(await page.evaluate(AUDIT))], [], module);
      await page.picture(`off-${module}`);
      await page.click("Switch on", { within: "main" });
      await page.settled();
      await page.waitForText(module === "privacy" ? "History" : "");
      assert.ok(!(await page.text("main")).includes("is switched off"), module);
    } finally {
      await send("PUT", `/platform/modules/${module}`, { enabled: true, options });
    }
  }
  await page.close();
});

// Who is signed in and which modules are on still answers; everything a screen shows does not.
const STILL_ANSWERS = /\/api\/v1\/(auth|users\/me|platform\/modules)/;

test("a screen whose data cannot be read says so", { skip: SKIP, timeout: 900_000 }, async () => {
  const { found } = await addresses();
  const page = await browser.newPage(LOOKS[0]);
  await page.breakServer((request) => STILL_ANSWERS.test(request.url));
  const bad = [];
  const only = process.env.CONSOLE_ONLY && new RegExp(process.env.CONSOLE_ONLY);
  // Forms for a new record ask the server for nothing they could fail on.
  for (const path of found.filter((p) => !/^\/(settings|alerts\/(rules|channels)\/new)|^\/connectors\/?$/.test(p) && (!only || only.test(p)))) {
    await page.open(path);
    const look = async (where) => {
      await new Promise((resolve) => setTimeout(resolve, 1500)); // the second try
      await page.settled();
      const text = await page.text("body");
      const said = /couldn.t|could not|cannot|can't|unavailable|not available|failed|Broken for this test|unknown/i.test(text);
      const stuck = page.problems.includes("still loading after 8 seconds");
      const crashed = page.problems.splice(0).filter((p) => p.startsWith("error:"));
      // Nothing was read, so nothing may be called empty. Not the column "No." of the ledger, nor the field "No SELECT *".
      const empty = text.match(/^(No|Nothing|None)\b(?!\.| SELECT).*$/m)?.[0];
      if (!said || stuck || empty || crashed.length) bad.push(`${where}: ${stuck ? "[still loading] " : ""}${empty ? `[says "${empty}"] ` : ""}${crashed.join(" ")} ${(await page.text("main")).replace(/\s+/g, " ").slice(0, 170)}`);
      await page.picture(`broken${where.replace(/[0-9a-f]{8}-[0-9a-f-]{27}/g, "id").replace(/[^a-z0-9]+/gi, "-")}`);
    };
    await look(path);
    const tabs = await page.evaluate(`[...document.querySelectorAll('main [role="tab"]')].map((t) => t.innerText.trim())`);
    for (const tab of tabs.slice(1)) {
      // "Find a column" asks the server nothing until a person searches.
      if (tab === "Find a column" || !(await page.has(tab, { within: "main" }))) continue;
      await page.click(tab, { within: "main" });
      await look(`${path} [${tab}]`);
    }
  }
  await page.close();
  assert.equal(bad.length, 0, `\n${bad.join("\n")}\n`);
});
