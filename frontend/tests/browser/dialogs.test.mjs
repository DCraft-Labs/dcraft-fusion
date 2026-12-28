/*
 * Presses every button of every screen and tab, and looks at each dialog that opens. The server refuses every
 * request that would change something, so that pressing is safe.
 */
import { after, before, test } from "node:test";
import assert from "node:assert/strict";
import { AUDIT } from "./audit.mjs";
import { launch, DESKTOP, SKIP } from "./chrome.mjs";
import { addresses } from "./routes.mjs";

let browser;
before(async () => { if (!SKIP) browser = await launch(); });
after(async () => { await browser?.close(); });

const DIALOG = '[role="dialog"], [role="alertdialog"]';
const namesOf = (selector) => `[...document.querySelectorAll(${JSON.stringify(selector)})]
  .filter((b) => b.getClientRects().length && !b.disabled && !["tab", "radio", "switch", "combobox", "checkbox"].includes(b.getAttribute("role")))
  .map((b) => (b.getAttribute("aria-label") ?? b.innerText).trim()).filter(Boolean)`;
/** One button of each kind: "Set the region of a" and "Set the region of b" open the same dialog. */
const kinds = (names) => [...new Map(names.map((n) => [n.split(/\s+/).slice(0, 2).join(" ").replace(/\d+/g, ""), n])).values()];

test("every dialog has names for its fields and can be left with Escape", { skip: SKIP, timeout: 1_800_000 }, async () => {
  const { found } = await addresses();
  const only = process.env.CONSOLE_ONLY && new RegExp(process.env.CONSOLE_ONLY);
  const page = await browser.newPage({ theme: "dark", size: DESKTOP });
  await page.breakServer((request) => request.method === "GET" || request.url.includes("/auth/"));
  const bad = [];
  const seen = new Set();
  const isOpen = () => page.evaluate(`!!document.querySelector(${JSON.stringify(DIALOG)})`);

  for (const path of found.filter((p) => !only || only.test(p))) {
    if (process.env.CONSOLE_PROGRESS) console.log(`${new Date().toISOString().slice(11, 19)} ${path}`);
    await page.open(path);
    const tabs = await page.evaluate(`[...document.querySelectorAll('main [role="tab"]')].map((t) => t.innerText.trim())`);
    for (const tab of [null, ...tabs.slice(1)]) {
      const back = async () => {
        await page.open(path);
        if (tab && (await page.has(tab, { within: "main" }))) await page.click(tab, { within: "main" });
      };
      if (tab) await back();
      /** Looks at the dialog that is open, if one is, and leaves it. */
      const look = async (opener) => {
        if (!(await isOpen())) return false;
        const title = await page.evaluate(`document.querySelector(${JSON.stringify(DIALOG)}).querySelector("h1, h2, h3")?.innerText ?? ""`);
        const key = `${title.replace(/\S+\.\S+/g, "")}`;
        if (!seen.has(key)) {
          seen.add(key);
          // The heading of the screen is hidden while a dialog covers it, and a refused request is this test's doing.
          const findings = (await page.evaluate(AUDIT)).filter((f) => !f.endsWith("main headings"));
          if (!title) findings.push("a dialog without a title");
          if (findings.length) bad.push(`${path} ${tab ?? ""} > ${opener} > ${title}\n    ${findings.join("\n    ")}`);
          await page.picture(`dialog-${title.replace(/[^a-z0-9]+/gi, "-").slice(0, 60)}`);
        }
        await page.press("Escape");
        // It stays a moment while it fades out.
        for (let i = 0; i < 30 && (await isOpen()); i++) await new Promise((resolve) => setTimeout(resolve, 100));
        if (await isOpen()) {
          bad.push(`${path} ${tab ?? ""} > ${opener} > ${title}: Escape does not close it`);
          await back();
        }
        await page.settled(); // the keyboard goes back a moment after the dialog is gone
        if (await page.evaluate("document.activeElement === document.body"))
          bad.push(`${path} ${tab ?? ""} > ${opener} > ${title}: the keyboard is lost after closing`);
        return true;
      };
      for (const name of kinds(await page.evaluate(namesOf("main button")))) {
        if (!(await page.has(name, { within: "main" }))) continue;
        const before = await page.evaluate("location.pathname");
        await page.click(name, { within: "main" });
        if (await page.evaluate(`!!document.querySelector('[role="menu"]')`)) {
          const items = await page.evaluate(namesOf('[role="menu"] [role="menuitem"]'));
          await page.press("Escape");
          for (const item of items) {
            // Start each item from a fresh screen: the one before may have changed it.
            await back();
            if (!(await page.has(name, { within: "main" }))) break;
            await page.click(name, { within: "main" });
            if (await page.has(item, { within: '[role="menu"]' })) {
              await page.click(item, { within: '[role="menu"]' });
              await look(`${name} > ${item}`);
            } // else it was a switch, such as show and hide
          }
          await back();
        } else await look(name);
        if ((await page.evaluate("location.pathname")) !== before) await back();
      }
      const crashed = page.problems.splice(0).filter((p) => p.startsWith("error:"));
      if (crashed.length) bad.push(`${path} ${tab ?? ""}: ${crashed.join(" ")}`);
    }
  }
  await page.close();
  console.log(`# ${seen.size} different dialogs: ${[...seen].sort().join(" | ")}`);
  assert.equal(bad.length, 0, `\n${bad.join("\n")}\n`);
});
