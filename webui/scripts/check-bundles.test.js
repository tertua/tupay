import { test } from "node:test";
import assert from "node:assert/strict";

import { boundaryViolations, importSpecifiers, stripComments } from "./check-bundles.mjs";

const PDF = "components/invoice/InvoiceDocument.jsx";
const OTHER = "lib/somethingElse.js";

test("a comment that names a package is not an import", () => {
  // The regression: src/lib/receiptDocument.js says "deliberately not
  // @react-pdf/renderer" in a comment and turned the strict gate red.
  const source = `// window — deliberately not @react-pdf/renderer (CI bundle boundary) and no
export const x = 1;
`;
  assert.deepEqual(boundaryViolations(OTHER, source), []);
  assert.deepEqual([...importSpecifiers(source)], []);
});

test("a commented-out import is not an import", () => {
  const source = `
// import { Document } from "@react-pdf/renderer";
/* import { PieChart } from "recharts"; */
export const x = 1;
`;
  assert.deepEqual(boundaryViolations(OTHER, source), []);
});

test("a real static import outside the allowlist violates", () => {
  const source = `import { Document } from "@react-pdf/renderer";\n`;
  const violations = boundaryViolations(OTHER, source);
  assert.equal(violations.length, 1);
  assert.match(violations[0], /PDF import is outside the on-demand boundary/);
});

test("the allowlisted file may import the guarded package", () => {
  const source = `import { Document, Page } from "@react-pdf/renderer";\n`;
  assert.deepEqual(boundaryViolations(PDF, source), []);
});

test("side-effect, dynamic and require imports all violate", () => {
  const sources = [
    `import "recharts";\n`,
    `const m = await import("recharts");\n`,
    `const m = require("recharts");\n`,
    `export * from "recharts";\n`,
    `import { PieChart } from "recharts/es6";\n`,
  ];
  for (const source of sources) {
    const violations = boundaryViolations(OTHER, source);
    assert.equal(violations.length, 1, source);
    assert.match(violations[0], /Recharts import is outside the chart pages/);
  }
});

test("stripComments keeps comment-like text inside strings", () => {
  const source = `const url = "http://example.com/a";\nimport x from "recharts";\n`;
  assert.equal(stripComments(source), source);
  assert.deepEqual([...importSpecifiers(source)], ["recharts"]);
});

test("a block comment does not swallow the import that follows it", () => {
  const source = `/* header */\nimport { PieChart } from "recharts";\n`;
  assert.deepEqual([...importSpecifiers(source)], ["recharts"]);
  assert.equal(boundaryViolations(OTHER, source).length, 1);
});
