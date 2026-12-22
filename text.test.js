// Run with: node --test
const test = require("node:test");
const assert = require("node:assert");
const { readFileSync } = require("node:fs");
const TEXT = require("./admin/text.js");

const names = (texts, before = "") => Object.entries(texts).flatMap(([name, text]) =>
  typeof text === "object" ? names(text, `${before}${name}.`) : `${before}${name}: ${typeof text}`).sort();

test("every text exists in both languages", () => assert.deepEqual(names(TEXT.de), names(TEXT.en)));

test("the page only uses texts that exist", () => {
  const html = readFileSync("admin/index.html", "utf8"), js = readFileSync("admin/page.js", "utf8");
  for (const [, name] of [...html.matchAll(/data-t(?:-placeholder)?="(\w+)"/g), ...js.matchAll(/\bt\.(\w+)/g)]) assert.ok(name in TEXT.en, name);
});
