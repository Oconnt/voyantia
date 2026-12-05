import { build } from "esbuild";
import { createHash } from "node:crypto";
import { readdir, readFile, writeFile } from "node:fs/promises";
await build({
  entryPoints: ["src/main.tsx"],
  outfile: "../../gateway/ui/workflow-dist/editor.js",
  bundle: true,
  minify: true,
  legalComments: "eof",
  format: "esm",
  target: "es2022",
  define: { "process.env.NODE_ENV": '"production"' },
});

// The HTML shell is always revalidated. Version its embedded assets so reopening
// a workflow loads the matching editor, including in an existing WebView.
const ui = "../../gateway/ui";
const shell = ui + "/workflows.html";
let html = await readFile(shell, "utf8");
for (const extension of ["js", "css"]) {
  const asset = "workflow-dist/editor." + extension;
  const digest = createHash("sha256")
    .update(await readFile(ui + "/" + asset))
    .digest("hex")
    .slice(0, 12);
  const ref = new RegExp(
    '(href|src)="workflow-dist/editor\\.' + extension + '(?:\\?v=[a-f0-9]+)?"',
  );
  if (!ref.test(html)) throw new Error("Missing editor asset: " + asset);
  html = html.replace(ref, '$1="' + asset + "?v=" + digest + '"');
}
await writeFile(shell, html);

// Distribute the license notices with the self-hosted production bundle.
const lock = JSON.parse(await readFile("package-lock.json", "utf8"));
const notices = [];
for (const [dir, pkg] of Object.entries(lock.packages)) {
  if (!dir || pkg.dev) continue;
  const files = (await readdir(dir))
    .filter((name) => /^(licen[cs]e|copying|notice)([.-]|$)/i.test(name))
    .sort();
  for (const file of files) {
    notices.push(
      dir.replace(/^node_modules\//, "") +
        " " +
        pkg.version +
        "\n" +
        (await readFile(dir + "/" + file, "utf8")),
    );
  }
}
await writeFile(
  "../../gateway/ui/workflow-dist/licenses.txt",
  notices.join("\n\n"),
);
