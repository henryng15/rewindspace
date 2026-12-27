// The extension host loads this module and awaits run() (@vscode/test-electron).
// It runs every *.test.js file next to it with mocha.
import { readdirSync } from "node:fs";
import * as path from "node:path";

import Mocha from "mocha";

export async function run(): Promise<void> {
  const mocha = new Mocha({ ui: "bdd", color: false, timeout: 60_000 });
  const files = readdirSync(__dirname).filter((n) => n.endsWith(".test.js")).sort();
  // A suite that finds no test must not pass.
  if (files.length === 0) throw new Error(`no *.test.js in ${__dirname}`);
  for (const name of files) mocha.addFile(path.join(__dirname, name));
  const failures = await new Promise<number>((resolve) => mocha.run(resolve));
  if (failures > 0) throw new Error(`${String(failures)} e2e tests failed`);
}
