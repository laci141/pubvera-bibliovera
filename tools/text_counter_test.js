// Static + behaviour checks for the live "N / 200" text counters.
// Reads index.html, or the HTML file given as the first argument (mutation run).
"use strict";
const fs = require("fs");
const path = require("path");
const vm = require("vm");

const file = process.argv[2] || path.join(__dirname, "..", "index.html");
const html = fs.readFileSync(file, "utf8").replace(/\r\n/g, "\n");
const go = fs.readFileSync(path.join(__dirname, "..", "main.go"), "utf8").replace(/\r\n/g, "\n");

let ran = 0, failed = 0;
function check(label, ok) {
  ran++;
  if (!ok) failed++;
  console.log((ok ? "PASS  " : "FAIL  ") + label);
}
const count = (re) => (html.match(re) || []).length;
const ids = ["auth_inst", "read_topic", "rise_topic", "mesh_org"];

// T1 markup
for (const id of ids) {
  check("T1 input " + id + " has maxlength=\"200\"", new RegExp("<input[^>]*id=\"" + id + "\"[^>]*maxlength=\"200\"").test(html));
  check("T1 one counter for " + id, count(new RegExp("<div class=\"text-counter\" id=\"" + id + "_cnt\" aria-live=\"polite\"></div>", "g")) === 1);
}
check("T1 no other maxlength in the page", count(/maxlength=/g) === 4);

// T2 CSS
const css = html.slice(html.indexOf("<style"), html.indexOf("</style>")).replace(/\s+/g, " ");
check("T2 grey base colour", /\.text-counter\.text-counter ?\{[^}]*color: ?#a0a0a0/.test(css));
check("T2 amber warn colour", /\.text-counter\.is-warn ?\{ ?color: ?#fbbf24 ?\}/.test(css));
check("T2 red over colour", /\.text-counter\.is-over ?\{ ?color: ?#ff8080 ?\}/.test(css));
check("T2 no inline style on counters", !/class="text-counter"[^>]*style=/.test(html));

// T3 limits agree with the server
const goMax = /maxNameChars\s*=\s*(\d+)/.exec(go);
const jsLim = /const FIELD_LIMITS=\{topic:(\d+),institution:(\d+),org:(\d+)\}/.exec(html);
check("T3 Go maxNameChars is 200", !!goMax && goMax[1] === "200");
check("T3 FIELD_LIMITS topic/institution/org all equal Go maxNameChars", !!jsLim && jsLim.slice(1).every((v) => v === goMax[1]));

// T4 behaviour of updateTextCounters in a tiny fake DOM
const m = /function updateTextCounters\(\)\{[^]*?\n\}\n/.exec(html);
check("T4 updateTextCounters found", !!m);
if (m) {
  const els = {}, cnts = {};
  for (const id of ids) {
    els["#" + id] = { value: "" };
    const cls = new Set();
    cnts["#" + id + "_cnt"] = { textContent: "", cls, classList: { add: (c) => cls.add(c), remove: (c) => cls.delete(c) } };
  }
  const sandbox = {
    FIELD_LIMITS: { topic: 200, institution: 200, org: 200 },
    LENGTH_FIELDS: { auth_inst: "institution", read_topic: "topic", rise_topic: "topic", mesh_org: "org" },
    $: (sel) => els[sel] || cnts[sel] || null,
  };
  vm.createContext(sandbox);
  vm.runInContext(m[0] + "\nthis.update = updateTextCounters;", sandbox);
  const probe = (v) => { els["#auth_inst"].value = v; sandbox.update(); return cnts["#auth_inst_cnt"]; };
  let c = probe("");
  check("T4 empty -> '0 / 200', grey", c.textContent === "0 / 200" && !c.cls.has("is-warn") && !c.cls.has("is-over"));
  c = probe("a".repeat(179));
  check("T4 179 -> grey", c.textContent === "179 / 200" && !c.cls.has("is-warn"));
  c = probe("a".repeat(180));
  check("T4 180 -> amber", c.textContent === "180 / 200" && c.cls.has("is-warn") && !c.cls.has("is-over"));
  c = probe("a".repeat(200));
  check("T4 200 -> amber, not red", c.cls.has("is-warn") && !c.cls.has("is-over"));
  c = probe("a".repeat(201));
  check("T4 201 -> red", c.textContent === "201 / 200" && c.cls.has("is-over"));
  c = probe("a".repeat(201).slice(0, 150));
  check("T4 back to 150 clears amber and red", !c.cls.has("is-warn") && !c.cls.has("is-over"));
  c = probe("😀".repeat(120));
  check("T4 emoji counted as characters (120, not 240)", c.textContent === "120 / 200");
  els["#auth_inst"].value = "";
  els["#mesh_org"].value = "x".repeat(185);
  sandbox.update();
  check("T4 each counter reads its own field", cnts["#auth_inst_cnt"].textContent === "0 / 200" && cnts["#mesh_org_cnt"].textContent === "185 / 200" && cnts["#mesh_org_cnt"].cls.has("is-warn"));
}

// T5 wiring
check("T5 input listener on every limited field", /input\.addEventListener\("input",updateTextCounters\)/.test(html) && /Object\.keys\(LENGTH_FIELDS\)\.forEach\(id=>\{\s*const input=\$\("#"\+id\);\s*if\(input&&typeof input\.addEventListener==="function"\)/.test(html));
check("T5 initial refresh after the listeners", /\}\);\nupdateTextCounters\(\);\n\n\/\/ ── Min year/.test(html));
check("T5 refresh after the saved-form restore", /if\(s\.morg\)\$\("#mesh_org"\)\.value=s\.morg;\n\}catch\(e\)\{\}\}\)\(\);\nupdateTextCounters\(\);/.test(html));

console.log("\n" + (ran - failed) + "/" + ran + " passed");
process.exit(failed ? 1 : 0);
