// UI fuzzer ("monkey test") for web projects, run by `ws fuzz` after a release.
//
// It drives the running app like an unpredictable user: random clicks on visible controls,
// random input (empty, huge, unicode, injection-shaped strings), Enter, back navigation. It
// fails on uncaught exceptions, console errors, HTTP 5xx responses or a crashed page.
// The run is reproducible: the seed is printed as `WS_REPRO_ENV: WS_FUZZ_SEED=<n>` and ws
// replays it in the acceptance check of the fix, so the gate re-runs the same case.
//
// Declare it in ws.yaml (the app is started from the project's verify config):
//   fuzz:
//     - name: ui
//       server: true
//       run: node ../../verify/fuzz.mjs
//
// Exit codes: 0 sin hallazgos, 1 hallazgo en la app, 2 error del propio fuzzer (no abre iniciativa).
// Env: WS_BASE_URL, WS_FEATURE_MAP (optional, JSON), WS_EVIDENCE_DIR, WS_FUZZ_SEED,
// WS_FUZZ_ACTIONS (actions per feature, default 200).
import { mkdir, readFile, writeFile } from "node:fs/promises";
import path from "node:path";
import { createRequire } from "node:module";

// Any crash of this script is the fuzzer's own failure (exit 2), never a finding about the app.
for (const ev of ["uncaughtException", "unhandledRejection"]) {
  process.on(ev, (err) => {
    console.error(`verify/fuzz.mjs: error propio (${ev}): ${err?.stack ?? err}`);
    process.exit(2);
  });
}

const require = createRequire(import.meta.url);
let chromium;
try {
  ({ chromium } = require("playwright"));
} catch (err) {
  // Missing Playwright is a broken environment, not a finding about the app: exit 2.
  console.error(`verify/fuzz.mjs: no se pudo cargar playwright (¿falta \`npm ci\` en verify/?): ${err?.message ?? err}`);
  process.exit(2);
}

const baseURL = process.env.WS_BASE_URL;
if (!baseURL) {
  console.error("verify/fuzz.mjs: falta WS_BASE_URL (declara verify.base_url y server: true en ws.yaml)");
  process.exit(2);
}
const outDir = process.env.WS_EVIDENCE_DIR || ".";
const actions = Number(process.env.WS_FUZZ_ACTIONS || 200);
const seed = Number(process.env.WS_FUZZ_SEED || Math.floor(Math.random() * 2 ** 31));
console.log(`WS_REPRO_ENV: WS_FUZZ_SEED=${seed}`);

// mulberry32: small deterministic PRNG so a seed replays the same choices.
let state = seed >>> 0;
function rand() {
  state = (state + 0x6d2b79f5) >>> 0;
  let t = state;
  t = Math.imul(t ^ (t >>> 15), t | 1);
  t ^= t + Math.imul(t ^ (t >>> 7), t | 61);
  return ((t ^ (t >>> 14)) >>> 0) / 4294967296;
}
const pick = (xs) => xs[Math.floor(rand() * xs.length)];

// Boundary values are where bugs live: half of the inputs come from this short list.
const extremes = ["", "a".repeat(5000), "ñandú 😀 中文 عربى", "' OR 1=1 --", "<script>alert(1)</script>", "-1", "\u0000​"];
const ordinary = [" ", "0", "1e309", "NaN", "../../etc/passwd", "@", "2026-02-30", "null", "{}", "[]", "hola", "12345"];
const randomInput = () => (rand() < 0.5 ? pick(extremes) : pick(ordinary));

// Navigation failures (server down, timeouts) are findings about the app.
async function navigate(page, url, problems) {
  try {
    await page.goto(url, { waitUntil: "load", timeout: 15000 });
    return true;
  } catch (err) {
    problems.push(`navegación a ${url} falló: ${String(err?.message ?? err).split("\n")[0]}`);
    return false;
  }
}

let paths = ["/"];
if (process.env.WS_FEATURE_MAP) {
  const map = JSON.parse(await readFile(process.env.WS_FEATURE_MAP, "utf8"));
  paths = [...new Set(map.features.map((f) => f.path || "/"))];
}

let origin;
try {
  origin = new URL(baseURL).origin;
} catch (err) {
  console.error(`verify/fuzz.mjs: WS_BASE_URL inválida (${baseURL}): ${err?.message ?? err}`);
  process.exit(2);
}
let browser;
try {
  browser = await chromium.launch();
} catch (err) {
  // The browser failing to start (not installed, no display libs) is the environment's fault.
  console.error(`verify/fuzz.mjs: no se pudo iniciar el navegador (¿falta \`npx playwright install chromium\`?): ${err?.message ?? err}`);
  process.exit(2);
}
const failures = [];
const fuzzerErrors = [];
try {
  for (const start of paths) {
    const context = await browser.newContext({ baseURL });
    const page = await context.newPage();
    const log = [];
    const problems = [];
    page.on("dialog", (d) => d.dismiss().catch(() => {}));
    page.on("pageerror", (e) => problems.push(`pageerror: ${e.message}`));
    page.on("console", (m) => m.type() === "error" && problems.push(`console.error: ${m.text()}`));
    page.on("response", (r) => r.status() >= 500 && problems.push(`HTTP ${r.status()} ${new URL(r.url()).pathname}`));
    page.on("crash", () => problems.push("la página se cayó (crash)"));
    try {
      if (await navigate(page, start, problems)) for (let i = 0; i < actions && problems.length === 0; i++) {
        if (new URL(page.url()).origin !== origin) {
          log.push(`${i}: fuera del origen, vuelve a ${start}`);
          await navigate(page, start, problems);
          continue;
        }
        const roll = rand();
        if (roll < 0.5) {
          const targets = await page.locator("a:visible, button:visible, [role=button]:visible, input[type=submit]:visible, input[type=checkbox]:visible, select:visible").all();
          if (targets.length === 0) continue;
          const t = pick(targets);
          log.push(`${i}: click ${(await t.evaluate((el) => el.outerHTML.slice(0, 80))).replace(/\s+/g, " ")}`);
          await t.click({ timeout: 2000, noWaitAfter: true }).catch(() => {});
        } else if (roll < 0.85) {
          const fields = await page.locator("input:visible:not([type=submit]):not([type=checkbox]):not([type=file]), textarea:visible").all();
          if (fields.length === 0) continue;
          const f = pick(fields);
          const value = randomInput();
          log.push(`${i}: fill ${JSON.stringify(value.slice(0, 30))}`);
          await f.fill(value, { timeout: 2000 }).catch(() => {});
          const after = rand();
          if (after < 0.35) {
            log.push(`${i}: Enter`);
            await f.press("Enter", { timeout: 2000 }).catch(() => {});
          } else if (after < 0.85) {
            // users type and then press a button: submit-like controls right after input
            const buttons = await page.locator("button:visible, input[type=submit]:visible, [role=button]:visible").all();
            if (buttons.length > 0) {
              const b = pick(buttons);
              log.push(`${i}: click ${(await b.evaluate((el) => el.outerHTML.slice(0, 80))).replace(/\s+/g, " ")}`);
              await b.click({ timeout: 2000, noWaitAfter: true }).catch(() => {});
            }
          }
        } else if (roll < 0.92) {
          log.push(`${i}: back`);
          await page.goBack({ timeout: 3000 }).catch(() => {});
        } else {
          log.push(`${i}: reload`);
          await page.reload({ timeout: 5000 }).catch(() => {});
        }
        await page.waitForTimeout(50);
      }
    } catch (err) {
      // A bug in this script is not a finding about the app: report it and exit 2.
      fuzzerErrors.push(`${start}: ${err?.stack ?? err}`);
    }
    if (problems.length > 0) {
      const dir = path.join(outDir, "fuzz");
      await mkdir(dir, { recursive: true });
      const shot = path.join(dir, `failure-${failures.length}.png`);
      await page.screenshot({ path: shot, fullPage: true }).catch(() => {});
      failures.push({ start, problems, steps: log });
      // WS_FINDING is the stable signature ws uses to deduplicate findings: it must not
      // contain anything that depends on the seed (steps, counters, timings).
      console.log(`WS_FINDING: ${problems[0]} (desde ${start})`);
      console.log(`✗ ${problems[0]} (desde ${start})`);
      for (const p of problems.slice(1)) console.log(`  ${p}`);
      console.log(`  pasos:\n    ${log.slice(-15).join("\n    ")}`);
    } else {
      console.log(`✓ ${start}: ${actions} acciones sin errores`);
    }
    await context.close();
  }
} finally {
  await browser.close();
}
await mkdir(outDir, { recursive: true }).catch(() => {});
await writeFile(path.join(outDir, "fuzz-report.json"), JSON.stringify({ seed, actions, failures }, null, 2)).catch(() => {});
if (fuzzerErrors.length > 0) {
  console.error(`verify/fuzz.mjs falló por un error propio (no es un hallazgo de la app):\n${fuzzerErrors.join("\n")}`);
  // Real findings seen before the script's own errors are still reported: exit 1, never lost as exit 2.
  process.exit(failures.length > 0 ? 1 : 2);
}
process.exit(failures.length > 0 ? 1 : 0);
