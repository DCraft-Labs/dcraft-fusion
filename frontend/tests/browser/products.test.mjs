/*
 * The main path of each of the five products, done as a person would: find the thing, open it, act, read the answer.
 * Needs a console with some records; see the note at the top of chrome.mjs.
 */
import { after, before, test } from "node:test";
import assert from "node:assert/strict";
import { AUDIT } from "./audit.mjs";
import { launch, DESKTOP, SKIP } from "./chrome.mjs";
import { get, send } from "./routes.mjs";

let browser;
before(async () => { if (!SKIP) browser = await launch(); });
after(async () => { await browser?.close(); });

const rows = (body) => (Array.isArray(body) ? body : Object.values(body ?? {}).find(Array.isArray) ?? []);
const clean = async (page, where) => assert.deepEqual([...page.problems.splice(0), ...(await page.evaluate(AUDIT))], [], where);
const inDialog = `!!document.activeElement?.closest('[role="dialog"], [role="alertdialog"]')`;

/** Opens a dialog, checks that the keyboard is in it, and that Escape closes it and gives the keyboard back. */
async function dialog(page, opener, title) {
  await page.click(opener, { within: "main" });
  await page.waitForText(title);
  assert.ok(await page.evaluate(inDialog), `${title}: the keyboard is not in the dialog`);
  // The heading of the screen is hidden from readers while a dialog covers it.
  const found = [...page.problems.splice(0), ...(await page.evaluate(AUDIT))].filter((f) => !f.endsWith("main headings"));
  assert.deepEqual(found, [], title);
  await page.picture(`dialog-${title.replace(/[^a-z0-9]+/gi, "-")}`);
  await page.press("Escape");
  await page.settled();
  assert.ok(!(await page.evaluate(`!!document.querySelector('[role="dialog"], [role="alertdialog"]')`)), `${title}: Escape does not close it`);
  assert.notEqual(await page.evaluate("document.activeElement?.tagName"), "BODY", `${title}: the keyboard is lost after closing`);
}

async function screen(path) {
  const page = await browser.newPage({ theme: "dark", size: DESKTOP });
  await page.open(path);
  await clean(page, path);
  return page;
}

test("upkeep: from the list to a table and its price", { skip: SKIP, timeout: 90_000 }, async () => {
  const table = rows(await get("/upkeep/tables")).find((t) => t.table_ref);
  assert.ok(table, "needs a lake table");
  const page = await screen("/upkeep");
  await page.click(table.table_ref, { within: "main" });
  await page.waitForText("Run a job now");
  await clean(page, table.table_ref);
  await dialog(page, "Set price", "Price and limits");
  await page.close();
});

test("privacy: ask for an erasure, then read an earlier one", { skip: SKIP, timeout: 90_000 }, async () => {
  const done = rows(await get("/privacy/erasures"))[0];
  assert.ok(done, "needs an erasure request");
  const page = await screen("/privacy");
  await dialog(page, "Request erasure", "Request erasure");
  await page.open(`/privacy/${done.erasure_request_id}`);
  await page.waitForText("Erasure request");
  await clean(page, "the request");
  await page.close();
});

test("cost: estimate what a query reads", { skip: SKIP, timeout: 90_000 }, async () => {
  const table = rows(await get("/upkeep/tables")).find((t) => t.table_ref);
  assert.ok(table, "needs a lake table");
  const page = await screen("/cost");
  await page.click("Estimate a query", { within: "main" });
  await page.fill("Query", `select * from lake.${table.table_ref}`);
  await page.click("Estimate", { within: "form" });
  await page.waitForText("Confidence");
  await clean(page, "the estimate");
  await page.picture("path-cost");
  await page.close();
});

test("AI access: ask what somebody would get, with the keyboard", { skip: SKIP, timeout: 90_000 }, async () => {
  const table = rows(await get("/upkeep/tables")).find((t) => t.table_ref);
  assert.ok(table, "needs a lake table");
  const page = await screen("/ai-access");
  await page.fill("Table", table.table_ref);
  await page.press("Escape"); // the suggestions
  await page.press("Enter");
  await page.settled();
  await page.waitForText("You ");
  await clean(page, "the answer");
  await page.picture("path-ai-access");
  await page.close();
});

test("residency: where data is, and set a region", { skip: SKIP, timeout: 90_000 }, async () => {
  const page = await screen("/residency");
  await dialog(page, "Set the region of", "region");
  await page.click("Transfers", { within: "main" });
  await page.waitForText("Leaves the country");
  await clean(page, "transfers");
  await page.close();
});

test("privacy: the ways to erase a person in another application", { skip: SKIP, timeout: 120_000 }, async () => {
  // Its own place, retired at the end. Nothing is saved for it.
  const [person] = await get("/privacy/people-responsible");
  const place = await send("POST", "/privacy/places", { name: `browser test ${Date.now()}`, kind: "other", responsible_id: person.user_id });
  try {
    const page = await screen("/privacy?tab=places");
    await page.click("Set up", { within: "main" }); // the newest name sorts first
    await page.waitForText("How a person is erased");
    for (const way of ["Ask the person responsible", "Erase in HubSpot", "Erase in Stripe", "Erase in Salesforce", "Delete the Atlassian account"]) {
      const shown = await page.evaluate(`document.querySelector('[role="dialog"] [role="combobox"]').innerText.trim()`);
      if (shown !== way) {
        await page.click(shown, { within: '[role="dialog"]' });
        await page.click(way, { within: '[role="listbox"]' });
      }
      const found = [...page.problems.splice(0), ...(await page.evaluate(AUDIT))].filter((f) => !f.endsWith("main headings"));
      assert.deepEqual(found, [], way);
      await page.picture(`privacy-way-${way.replace(/[^a-z0-9]+/gi, "-")}`);
    }
    await page.press("Escape");
    await page.close();
  } finally {
    await send("POST", `/privacy/places/${place.privacy_place_id}/retire`);
  }
});
