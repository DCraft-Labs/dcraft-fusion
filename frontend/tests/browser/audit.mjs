/**
 * Looks at the screen that is open and says what a person would stumble over. Runs inside the page.
 */
export const AUDIT = `(() => {
  const found = [];
  const shown = (el) => el.getClientRects().length > 0 && getComputedStyle(el).visibility !== "hidden" && !el.closest('[aria-hidden="true"], [inert], .sr-only');
  const say = (el) => (el.outerHTML || "").replace(/ class="[^"]*"/g, "").slice(0, 140);
  const byIds = (ids) => (ids || "").split(" ").map((id) => document.getElementById(id)?.textContent ?? "").join("").trim();
  const nameOf = (el) =>
    el.getAttribute("aria-label")?.trim() || byIds(el.getAttribute("aria-labelledby")) ||
    [...(el.labels ?? [])].map((l) => l.textContent).join("").trim() || el.getAttribute("title")?.trim() ||
    (el.matches("input, select, textarea") ? "" : el.textContent.trim() || el.querySelector("img[alt]")?.alt || el.querySelector("svg title")?.textContent || "");

  for (const el of document.querySelectorAll('input:not([type="hidden"]), select, textarea, [role="combobox"], [role="switch"], [role="checkbox"], [role="radiogroup"]')) {
    // A Radix select keeps a hidden native copy of itself.
    if (!shown(el) || el.tabIndex === -1 && el.matches("select")) continue;
    if (el.matches('[role="combobox"]') ? !(el.getAttribute("aria-label") || el.getAttribute("aria-labelledby") || el.labels?.length || el.closest("label")) : !nameOf(el) && !el.closest("label")?.textContent.trim())
      found.push("field without a label: " + say(el));
  }
  for (const el of document.querySelectorAll('button, a[href], [role="button"], [role="tab"]')) {
    if (shown(el) && !nameOf(el)) found.push("control without a name: " + say(el));
  }
  for (const img of document.images) {
    if (img.complete && img.naturalWidth === 0) found.push("broken picture: " + img.getAttribute("src"));
  }
  const clickable = new Set();
  for (const el of document.querySelectorAll("main *, [role=dialog] *")) {
    if (getComputedStyle(el).cursor !== "pointer" || !shown(el)) continue;
    if (el.closest('a[href], button, label, input, select, textarea, summary, [tabindex]:not([tabindex="-1"]), [role="option"]')) continue;
    if (el.querySelector('a[href], button, input, [tabindex="0"]')) continue;
    // A row that opens is reached through the link in it.
    if (el.closest("tr")?.querySelector('a[href], button')) continue;
    if (el.parentElement && clickable.has(el.parentElement)) { clickable.add(el); continue; }
    clickable.add(el);
    found.push("cannot be reached by keyboard: " + say(el));
  }
  const wide = document.documentElement.scrollWidth - innerWidth;
  if (wide > 1) {
    const worst = [...document.querySelectorAll("main *")].filter((el) => el.getBoundingClientRect().right > innerWidth + 1 && shown(el) && !el.closest(".overflow-x-auto, .overflow-auto"));
    found.push("wider than the screen by " + wide + "px: " + (worst[0] ? say(worst[0]) : ""));
  }
  const headings = [...document.querySelectorAll("h1")].filter(shown).length;
  if (headings !== 1) found.push(headings + " main headings");

  // Words only the people who build the product use.
  const text = document.body.innerText;
  for (const [what, pattern] of [
    ["a migration id", /\\bo1a0+\\d+/i],
    ["a wave or a chat of the build", /\\bwave ?\\d\\b|\\bchats?\\b(?! completion)/i],
    ["undefined, null or NaN", /(^|[\\s:(])(undefined|null|NaN|\\[object Object\\])($|[\\s.,)%])/],
    ["a time since 1970", /\\b\\d{4,}d \\d+h\\b|01\\/01\\/1970|1\\/1\\/1970/],
  ]) {
    const hit = text.match(pattern);
    if (hit) found.push("shows " + what + ": " + text.slice(Math.max(0, hit.index - 40), hit.index + 60).replace(/\\n/g, " "));
  }
  return [...new Set(found)].slice(0, 12);
})()`;
