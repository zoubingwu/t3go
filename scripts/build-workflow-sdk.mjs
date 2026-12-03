// Bundle the public scripting API with the same locked toolchain as the upstream client.
import { realpathSync } from "node:fs";
import { createRequire } from "node:module";
import { join, resolve } from "node:path";
import { fileURLToPath, pathToFileURL } from "node:url";

const source = realpathSync(resolve(process.argv[2]));
const web = join(source, "apps/web");
const require = createRequire(join(web, "package.json"));
const { rolldown } = await import(pathToFileURL(require.resolve("vite/rolldown")).href);
const local = fileURLToPath(new URL("../internal/workflows/", import.meta.url));
const bundle = await rolldown({
  input: join(local, "loader.mjs"),
  platform: "node",
  plugins: [
    {
      name: "workflow-result-codecs",
      transform(code, id) {
        if (id === join(source, "apps/server/src/workflows/workflow.ts")) {
          return (
            code +
            "\nexport { ANY_JSON, untypedResult, encodeFailure, stepAs, END_RETRY, holding, PLACE_PREFIX };"
          );
        }
      },
    },
  ],
  resolve: {
    alias: {
      "t3-workflow-error": join(source, "apps/server/src/workflows/workflow.ts"),
      "t3-workflow-agent": join(source, "apps/server/src/workflows/workflowAgent.ts"),
      "t3-workflow-output": join(source, "apps/server/src/orchestration-v2/runOutput.ts"),
      "t3-workflow-forge": join(source, "apps/server/src/workflows/WorkflowForge.ts"),
      "t3-workflow-services": join(source, "apps/server/src/workflows/Workflows.ts"),
      "t3-step-services": join(source, "apps/server/src/workflows/stepServices.ts"),
      "t3-workflow-api": join(source, "apps/server/src/workflows/api.ts"),
    },
    modules: ["node_modules", join(web, "node_modules")],
  },
  onwarn(warning, warn) {
    if (warning.code === "UNRESOLVED_IMPORT") throw new Error(warning.message);
    warn(warning);
  },
});
try {
  await bundle.write({
    file: join(local, "../extras/loader.bundle.mjs"),
    format: "esm",
    minify: true,
    codeSplitting: false,
  });
} finally {
  await bundle.close();
}
