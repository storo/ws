// Runtime verification driver for web projects, invoked by `ws verify` as a verify step.
//
// It walks the project's feature map (what a user can do), drives the running app with
// Playwright, and leaves evidence in $WS_EVIDENCE_DIR: one screenshot per feature, console
// errors, failed requests and Chrome DevTools Protocol performance metrics.
//
// Env provided by ws: WS_BASE_URL, WS_FEATURE_MAP (JSON), WS_EVIDENCE_DIR, WS_PROJECT.
// Setup once: `cd verify && npm install && npx playwright install chromium`.
//
// Feature step vocabulary (features.yaml):
//   - goto: /path
//   - click: "css selector"
//   - fill: { selector: "#email", value: "a@b.c" }
//   - press: { selector: "#q", key: "Enter" }
//   - expect_text: "texto visible"
//   - expect_visible: "css selector"
//   - wait_for: "css selector"
//   - screenshot: name
import { mkdir, readFile, writeFile } from "node:fs/promises";
import path from "node:path";
import { createRequire } from "node:module";

const require = createRequire(import.meta.url);
const { chromium } = require("playwright");

const baseURL = mustEnv("WS_BASE_URL");
const mapPath = mustEnv("WS_FEATURE_MAP");
const outDir = mustEnv("WS_EVIDENCE_DIR");
const only = (process.env.WS_FEATURES || "").split(",").map((s) => s.trim()).filter(Boolean);

function mustEnv(name) {
  const v = process.env[name];
  if (!v) {
    console.error(`verify/web.mjs: falta ${name} (¿declaraste base_url y feature_map en ws.yaml?)`);
    process.exit(2);
  }
  return v;
}

function safe(name) {
  return String(name).replace(/[^a-zA-Z0-9._-]+/g, "_");
}

async function runStep(page, step, featureDir, shots) {
  const [kind, arg] = Object.entries(step)[0] ?? [];
  switch (kind) {
    case "goto":
      await page.goto(new URL(arg, baseURL).toString(), { waitUntil: "networkidle" });
      return;
    case "click":
      await page.locator(arg).first().click();
      return;
    case "fill":
      await page.locator(arg.selector).first().fill(String(arg.value));
      return;
    case "press":
      await page.locator(arg.selector).first().press(arg.key);
      return;
    case "expect_text":
      await page.getByText(String(arg), { exact: false }).first().waitFor({ state: "visible", timeout: 10_000 });
      return;
    case "expect_visible":
    case "wait_for":
      await page.locator(arg).first().waitFor({ state: "visible", timeout: 10_000 });
      return;
    case "screenshot": {
      const file = path.join(featureDir, `${safe(arg)}.png`);
      await page.screenshot({ path: file, fullPage: true });
      shots.push(path.relative(outDir, file));
      return;
    }
    default:
      throw new Error(`step desconocido: ${JSON.stringify(step)}`);
  }
}

const map = JSON.parse(await readFile(mapPath, "utf8"));
const features = map.features.filter((f) => only.length === 0 || only.includes(f.id));
if (features.length === 0) {
  console.error("verify/web.mjs: ninguna feature para verificar");
  process.exit(2);
}

const browser = await chromium.launch();
const summary = [];
let failed = 0;
try {
  for (const feature of features) {
    const featureDir = path.join(outDir, safe(feature.id));
    await mkdir(featureDir, { recursive: true });
    const context = await browser.newContext({ baseURL, recordVideo: { dir: featureDir } });
    const page = await context.newPage();
    const consoleErrors = [];
    const failedRequests = [];
    page.on("console", (m) => m.type() === "error" && consoleErrors.push(m.text()));
    page.on("pageerror", (e) => consoleErrors.push(String(e)));
    page.on("requestfailed", (r) => failedRequests.push(`${r.method()} ${r.url()} ${r.failure()?.errorText ?? ""}`));
    page.on("response", (r) => r.status() >= 500 && failedRequests.push(`${r.status()} ${r.url()}`));
    const cdp = await context.newCDPSession(page);
    await cdp.send("Performance.enable");
    const shots = [];
    const result = { id: feature.id, description: feature.description, ok: true, error: null, screenshots: shots };
    try {
      await page.goto(feature.path || "/", { waitUntil: "networkidle" });
      for (const step of feature.steps ?? []) await runStep(page, step, featureDir, shots);
      const final = path.join(featureDir, "final.png");
      await page.screenshot({ path: final, fullPage: true });
      shots.push(path.relative(outDir, final));
      const { metrics } = await cdp.send("Performance.getMetrics");
      result.cdpMetrics = Object.fromEntries(metrics.map((m) => [m.name, m.value]));
      if (consoleErrors.length) throw new Error(`errores de consola: ${consoleErrors.join(" | ")}`);
      if (failedRequests.length) throw new Error(`requests fallidos: ${failedRequests.join(" | ")}`);
    } catch (err) {
      result.ok = false;
      result.error = String(err?.message ?? err);
      failed++;
      try {
        await page.screenshot({ path: path.join(featureDir, "error.png"), fullPage: true });
      } catch {}
    }
    result.consoleErrors = consoleErrors;
    result.failedRequests = failedRequests;
    await context.close();
    summary.push(result);
    console.log(`${result.ok ? "✓" : "✗"} ${feature.id}: ${feature.description}${result.error ? ` — ${result.error}` : ""}`);
  }
} finally {
  await browser.close();
}
await writeFile(path.join(outDir, "features.json"), JSON.stringify(summary, null, 2));
process.exit(failed ? 1 : 0);
