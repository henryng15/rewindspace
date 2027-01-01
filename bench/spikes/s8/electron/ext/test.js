const vscode = require("vscode");
exports.run = async () => console.log(`s8: VS Code ${vscode.version} ran the test on ${process.platform} ${process.arch}`);
