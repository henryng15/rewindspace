// Starts a downloaded VS Code stable with an empty extension and no display
// tool (spike S8, question 12). Run with NODE_PATH at extension/node_modules.
const path = require("node:path");
const { runTests } = require("@vscode/test-electron");

const ext = path.join(__dirname, "ext");
const started = Date.now();
runTests({
  extensionDevelopmentPath: ext,
  extensionTestsPath: path.join(ext, "test.js"),
  launchArgs: ["--disable-extensions"],
}).then(
  () => console.log(`s8: passed in ${Date.now() - started} ms`),
  (err) => {
    console.error("s8: failed", err);
    process.exit(1);
  },
);
