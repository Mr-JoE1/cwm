#!/usr/bin/env node
// pages-contrast-check: WCAG 2.x contrast of the landing page's theme tokens
// (scripts/pages/assets/site.css). Reads the light :root block and the dark
// :root block inside @media (prefers-color-scheme: dark), then checks every
// text pair the page uses (>= 4.5:1) and control/focus outlines (>= 3:1).
// Exits 1 when any pair fails. Node, no dependencies.
"use strict";
const fs = require("fs");
const path = require("path");

const cssPath = process.argv[2] || path.join(__dirname, "pages", "assets", "site.css");
const css = fs.readFileSync(cssPath, "utf8");

function vars(body) {
  const out = {};
  const re = /--([a-z0-9-]+)\s*:\s*([^;]+);/g;
  let m;
  while ((m = re.exec(body)) !== null) out[m[1]] = m[2].trim();
  return out;
}
function rootBlock(from) {
  const at = css.indexOf(":root {", from);
  if (at < 0) throw new Error("no :root block after " + from);
  return { body: css.slice(at, css.indexOf("}", at)), at };
}
const light = rootBlock(0);
const darkAt = css.indexOf("@media (prefers-color-scheme: dark)");
if (darkAt < 0) throw new Error("no dark-scheme media block");
const dark = rootBlock(darkAt);
const themes = { light: vars(light.body), dark: Object.assign({}, vars(light.body), vars(dark.body)) };

function rgb(v) {
  const m = /^#([0-9a-f]{6})$/i.exec(v.trim());
  if (!m) throw new Error("not a #rrggbb colour: " + v);
  return [0, 2, 4].map((i) => parseInt(m[1].slice(i, i + 2), 16));
}
function lum(c) {
  const [r, g, b] = c.map((x) => {
    x /= 255;
    return x <= 0.03928 ? x / 12.92 : Math.pow((x + 0.055) / 1.055, 2.4);
  });
  return 0.2126 * r + 0.7152 * g + 0.0722 * b;
}
function ratio(a, b) {
  const [x, y] = [lum(rgb(a)), lum(rgb(b))].sort((p, q) => q - p);
  return (x + 0.05) / (y + 0.05);
}

const grounds = ["bg", "surface", "surface-2"];
const text = ["text", "text-strong", "muted", "link", "code", "accent"];
const pairs = [];
for (const t of text) for (const g of grounds) pairs.push([t, g, 4.5]);
pairs.push(["accent-ink", "accent-fill", 4.5], ["accent-ink", "accent-fill-hover", 4.5]);
for (const g of grounds) pairs.push(["control-line", g, 3], ["focus", g, 3], ["accent-fill", g, 3]);

let fail = 0;
for (const [name, t] of Object.entries(themes)) {
  console.log(`\n${name}`);
  for (const [fg, bg, min] of pairs) {
    const r = ratio(t[fg], t[bg]);
    const ok = r >= min;
    if (!ok) fail++;
    console.log(`  ${ok ? "ok  " : "FAIL"} ${fg.padEnd(17)} on ${bg.padEnd(17)} ${r.toFixed(2).padStart(6)}:1  (min ${min})`);
  }
}
console.log(fail ? `\n${fail} pair(s) below the minimum` : "\nall pairs pass");
process.exit(fail ? 1 : 0);
