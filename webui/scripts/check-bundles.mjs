import { gzipSync } from "node:zlib";
import { readdir, readFile } from "node:fs/promises";
import path from "node:path";
import { fileURLToPath } from "node:url";

const root = path.resolve(import.meta.dirname, "..");
const sourceRoot = path.join(root, "src");
const distRoot = path.join(root, "dist", "assets");
const baselinePath = path.join(root, "bundle-baseline.json");
const strict = process.env.BUNDLE_BUDGET === "strict";

// Both boundaries below are about real module imports. Scanning the raw file
// text with includes() instead flagged prose — a comment in
// src/lib/receiptDocument.js says "deliberately not @react-pdf/renderer" — and
// turned the strict gate red on a commit that imported nothing. Match module
// specifiers only, the same way scripts/check-no-provider-imports.mjs does.
const BOUNDARIES = [
  {
    specifier: "@react-pdf/renderer",
    allowlist: new Set([
      "components/invoice/InvoiceDocument.jsx",
      "components/invoice/InvoicePdfDownloadContent.jsx",
    ]),
    violation: (file) => `PDF import is outside the on-demand boundary: src/${file}`,
  },
  {
    specifier: "recharts",
    allowlist: new Set([
      "components/dashboard/DashboardCharts.jsx",
      "components/clients/ClientCharts.jsx",
      "components/reports/ReportsCharts.jsx",
    ]),
    violation: (file) => `Recharts import is outside the chart pages: src/${file}`,
  },
];

const SPECIFIER_PATTERNS = [
  /\bfrom\s*["']([^"'\n]+)["']/g, // import ... from "x" / export ... from "x"
  /\bimport\s*["']([^"'\n]+)["']/g, // side-effect import "x"
  /\bimport\s*\(\s*["']([^"'\n]+)["']\s*\)/g, // dynamic import("x")
  /\brequire\s*\(\s*["']([^"'\n]+)["']\s*\)/g, // require("x")
];

// stripComments blanks out // and /* */ comments while tracking string state,
// so a quote inside a comment cannot leak an "import" into the scan.
export function stripComments(source) {
  let out = "";
  let quote = null;
  for (let i = 0; i < source.length; i += 1) {
    const ch = source[i];
    const next = source[i + 1];
    if (quote) {
      out += ch;
      if (ch === "\\") {
        out += next ?? "";
        i += 1;
      } else if (ch === quote) {
        quote = null;
      }
      continue;
    }
    if (ch === '"' || ch === "'" || ch === "`") {
      quote = ch;
      out += ch;
      continue;
    }
    if (ch === "/" && next === "/") {
      while (i < source.length && source[i] !== "\n") i += 1;
      out += "\n";
      continue;
    }
    if (ch === "/" && next === "*") {
      i += 2;
      while (i < source.length && !(source[i] === "*" && source[i + 1] === "/")) i += 1;
      i += 1;
      out += " ";
      continue;
    }
    out += ch;
  }
  return out;
}

// importSpecifiers returns every module specifier a file actually references.
export function importSpecifiers(source) {
  const code = stripComments(source);
  const specifiers = new Set();
  for (const pattern of SPECIFIER_PATTERNS) {
    for (const match of code.matchAll(pattern)) specifiers.add(match[1]);
  }
  return specifiers;
}

// boundaryViolations reports the boundaries a single file breaks. A subpath of
// a guarded package (e.g. "recharts/es6") counts as the package itself.
export function boundaryViolations(relative, source) {
  const specifiers = [...importSpecifiers(source)];
  const hit = (pkg) => specifiers.some((s) => s === pkg || s.startsWith(`${pkg}/`));
  return BOUNDARIES.filter((b) => !b.allowlist.has(relative) && hit(b.specifier)).map((b) =>
    b.violation(relative)
  );
}

async function filesIn(directory) {
  const entries = await readdir(directory, { withFileTypes: true });
  const files = [];
  for (const entry of entries) {
    const file = path.join(directory, entry.name);
    if (entry.isDirectory()) files.push(...(await filesIn(file)));
    else if (/\.(jsx?|tsx?)$/.test(entry.name)) files.push(file);
  }
  return files;
}

function relativeSource(file) {
  return path.relative(sourceRoot, file).split(path.sep).join("/");
}

async function checkImports() {
  const violations = [];
  for (const file of await filesIn(sourceRoot)) {
    violations.push(...boundaryViolations(relativeSource(file), await readFile(file, "utf8")));
  }
  return violations;
}

async function bundleSizes() {
  const files = (await readdir(distRoot)).filter((file) => file.endsWith(".js"));
  return Promise.all(
    files.map(async (file) => {
      const content = await readFile(path.join(distRoot, file));
      return {
        file,
        bytes: content.length,
        gzipBytes: gzipSync(content, { level: 9 }).length,
      };
    })
  );
}

function formatBytes(bytes) {
  return `${(bytes / 1024).toFixed(1)} KB`;
}

// Resolve an entry chunk from its HTML file instead of a filename regex — dist holds other admin-*.js chunks (e.g. src/api/admin.js).
async function entryFile(htmlName) {
  try {
    const html = await readFile(path.join(root, "dist", htmlName), "utf8");
    const match = html.match(/<script[^>]+src="\/assets\/([\w-]+\.js)"/);
    return match ? match[1] : null;
  } catch {
    return null;
  }
}

async function main() {
  const baseline = JSON.parse(await readFile(baselinePath, "utf8"));
  const violations = await checkImports();
  let bundles;
  try {
    bundles = await bundleSizes();
  } catch {
    violations.push("dist/assets is missing; run bun run build first");
    bundles = [];
  }

  const entrySpecs = [
    { html: "index.html", label: "product entry", raw: baseline.entryRawBytes, gzip: baseline.entryGzipBytes },
    { html: "admin.html", label: "admin entry", raw: baseline.adminEntryRawBytes, gzip: baseline.adminEntryGzipBytes },
  ];

  const namedChunks = new Set(bundles.map(({ file }) => file.split("-")[0]));
  for (const required of baseline.requiredChunks) {
    if (!namedChunks.has(required)) violations.push(`${required} vendor chunk is missing`);
  }

  const budgetViolations = [];
  for (const spec of entrySpecs) {
    const file = await entryFile(spec.html);
    const entry = file && bundles.find((bundle) => bundle.file === file);
    if (!entry) {
      violations.push(`${spec.label} chunk missing (${spec.html} not in dist; run bun run build)`);
      continue;
    }
    if (entry.bytes > spec.raw) {
      budgetViolations.push(`${spec.label} raw size ${formatBytes(entry.bytes)} exceeds ${formatBytes(spec.raw)}`);
    }
    if (entry.gzipBytes > spec.gzip) {
      budgetViolations.push(`${spec.label} gzip size ${formatBytes(entry.gzipBytes)} exceeds ${formatBytes(spec.gzip)}`);
    }
  }

  console.log(`Bundle check (${strict ? "strict" : "advisory"})`);
  for (const bundle of bundles.sort((a, b) => b.bytes - a.bytes)) {
    console.log(`  ${bundle.file}: ${formatBytes(bundle.bytes)} raw, ${formatBytes(bundle.gzipBytes)} gzip`);
  }
  for (const message of [...violations, ...budgetViolations]) {
    console.warn(`${strict ? "ERROR" : "WARNING"}: ${message}`);
  }

  if (strict && (violations.length || budgetViolations.length)) process.exitCode = 1;
}

// Imported by check-bundles.test.js for the boundary helpers; only a direct run
// reads dist/ and sets the exit code.
if (process.argv[1] && path.resolve(process.argv[1]) === fileURLToPath(import.meta.url)) {
  await main();
}
