// Dockerfile and Dependabot checks for the MCP go-sdk dependency.
//
// Run: node tools/dockerfile_mcp_test.js [path/to/Dockerfile] [path/to/dependabot.yml]
//
// The web-builder stage must COPY go.mod and go.sum, RUN go mod download, and
// only then COPY the Go sources; mcp.go must be on that COPY line (a root .go
// file missing from it breaks the image). dependabot.yml must watch gomod.
// No RegExp and no backslashes: CR and LF are built with String.fromCharCode.
"use strict";
const fs = require("fs");
const path = require("path");

const CR = String.fromCharCode(13);
const LF = String.fromCharCode(10);
const root = path.join(__dirname, "..");
const dockerFile = process.argv[2] || path.join(root, "Dockerfile");
const depFile = process.argv[3] || path.join(root, ".github", "dependabot.yml");

function readLines(file) {
  let raw = fs.readFileSync(file, "utf8");
  if (raw.charCodeAt(0) === 0xfeff) raw = raw.slice(1);
  return raw.split(CR + LF).join(LF).split(LF);
}

let failed = 0;
function check(label, ok) {
  if (!ok) failed++;
  console.log((ok ? "PASS" : "FAIL") + "  " + label);
}

const lines = readLines(dockerFile).map((l) => l.trim());
const webFrom = lines.findIndex((l) => l.toUpperCase().startsWith("FROM ") && l.endsWith(" AS web-builder"));
if (webFrom < 0) {
  console.error("FAIL: no web-builder stage in " + dockerFile + " - refusing to pass silently");
  process.exit(1);
}
let stageEnd = lines.findIndex((l, i) => i > webFrom && l.toUpperCase().startsWith("FROM "));
if (stageEnd < 0) stageEnd = lines.length;
const stage = [];
for (let i = webFrom + 1; i < stageEnd; i++) {
  if (lines[i] !== "" && !lines[i].startsWith("#")) stage.push({ i: i, l: lines[i] });
}
const words = (l) => l.split(" ").filter((w) => w !== "");

const modCopy = stage.find((s) => {
  const w = words(s.l);
  return w[0] === "COPY" && w.includes("go.mod") && w.includes("go.sum");
});
check("web-builder has COPY go.mod go.sum", !!modCopy);

const download = stage.find((s) => {
  const w = words(s.l);
  return w[0] === "RUN" && w[1] === "go" && w[2] === "mod" && w[3] === "download";
});
check("web-builder has RUN go mod download", !!download);

const srcCopy = stage.find((s) => {
  const w = words(s.l);
  return w[0] === "COPY" && w.some((x) => x.endsWith(".go"));
});
check("web-builder has a COPY of the .go files", !!srcCopy);
check("COPY go.mod go.sum comes before RUN go mod download", !!modCopy && !!download && modCopy.i < download.i);
check("RUN go mod download comes before the COPY of the .go files", !!download && !!srcCopy && download.i < srcCopy.i);
check("mcp.go is on the COPY of the Go sources", !!srcCopy && words(srcCopy.l).includes("mcp.go"));
check("main.go is on the COPY of the Go sources", !!srcCopy && words(srcCopy.l).includes("main.go"));

const dep = readLines(depFile).map((l) => l.trim());
const eco = dep.filter((l) => l.startsWith("- package-ecosystem:") || l.startsWith("package-ecosystem:"))
  .map((l) => l.split(":").slice(1).join(":").trim().split('"').join(""));
check("dependabot.yml has package-ecosystem gomod (found " + eco.join(", ") + ")", eco.includes("gomod"));
check("dependabot.yml keeps package-ecosystem github-actions", eco.includes("github-actions"));

if (failed) {
  console.error(failed + " check(s) failed");
  process.exit(1);
}
console.log("all dockerfile mcp checks pass");
