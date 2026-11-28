# ws

CLI en Go para trabajar con agentes de código (Claude Code) sobre **varios proyectos relacionados**, cada uno con su propio repo, coordinados desde un meta-repo. La calidad no depende de prosa en AGENTS.md: la imponen reglas deterministas, checks, verificación runtime con evidencia, un juez ciego y un gate de merge.

Basado en la pirámide de confianza de "All Code Is Slop (Except Mine)" (Lauren Tan, AI Engineer CODE 2026): atrapar cada error en la capa más barata posible y convertir cada corrección en un check.

```
          ┌──────────────┐  5. revisión humana   → evidencia + veredicto, no diffs
          │   prosa      │  4. AGENTS.md corto, .claude/agents, .claude/commands
        ┌─┴──────────────┴─┐ 3. verificación     → ws verify (Playwright + CDP, feature map, evidencia con hash)
      ┌─┴──────────────────┴─┐ 2. estático       → ws check: rules/*.yaml con fixtures + checks por proyecto
    ┌─┴──────────────────────┴─┐ 1. codebase     → reglas boundary entre módulos, APIs que hacen imposible el error
```

## Instalación


```bash
go install ./cmd/ws          # desde este repo (deps vendorizadas, no requiere red)
ws doctor                    # git, gh, claude, node, ws en el PATH
```

En Windows funciona con `cmd`; si tus comandos usan sintaxis sh, define `WS_SHELL=bash` (Git Bash).

## Crear un workspace

```bash
ws init ~/code/mi-workspace --name mi-workspace
cd ~/code/mi-workspace
ws project add contracts --repo git@github.com:org/contracts.git --stack go --check "test=go test ./..."
ws project add api --repo git@github.com:org/api.git --depends-on contracts --check "test=go test ./..."
ws project add web --repo git@github.com:org/web.git --depends-on api --check "typecheck=npx tsc --noEmit"
ws sync
cd verify && npm ci && npx playwright install chromium   # verificación web
```

Proyectos con dependencias que no viven en git (p. ej. `node_modules`) declaran `setup` en `ws.yaml` para que el checkout limpio de `ws ship` las instale antes de correr los checks:

```yaml
  - name: web
    repo: git@github.com:org/web.git
    setup: npm ci
```

`ws init` crea:

| Archivo | Para qué |
|---|---|
| `ws.yaml` | proyectos, dependencias, checks, verify, fuzz, comandos de agentes |
| `.claude/settings.json` | hooks: PreToolUse (protege checks/evidencia, ciega al juez), PostToolUse (reglas sobre el archivo editado), Stop (no deja terminar con `ws check --affected` en rojo, máx. 3 veces) |
| `.claude/agents/implementer.md`, `judge.md` | implementador y juez ciego (prompt del juez verbatim) |
| `.claude/commands/` | `/initiative`, `/correct` (corrección → regla), `/judge`, `/ship` |
| `rules/` | reglas del workspace; ejemplos en `docs/rule-examples/` |
| `verify/web.mjs` | driver Playwright + CDP que recorre el feature map y deja capturas, video, errores de consola y métricas |
| `.github/workflows/` | `ws-check` (inner loop en CI) y `ws-loop` (outer loop post-release) |
| `AGENTS.md`, `CLAUDE.md`, `docs/pyramid.md` | prosa mínima |

## Flujo (inner loop)

```bash
ws initiative new "Login SSO" --projects api,web --requirement-file req.md \
  --accept "api=go test ./auth -run TestSSO"   # requerimiento verbatim + criterios deterministas
ws initiative start <id>        # rama ws/<id> en cada proyecto (sin tracking de main)
claude                          # el agente trabaja; hooks aplican reglas y bloquean el Stop en rojo
ws check --initiative <id>      # rules + static en proyectos de la iniciativa y sus dependientes
ws initiative commit <id>       # lo juzgado tiene que ser exactamente lo que se mergea
ws verify <id>                  # evidencia en initiatives/<id>/evidence, ligada al fingerprint del código
ws judge run <id>               # juez nuevo (WS_ROLE=judge): solo requerimiento + diff + comandos
ws gate <id>                    # diagnóstico: checks, evidencia y PASS registrados sobre el código actual
ws ship <id> --auto-merge       # (humano) publica evidencia en el meta-repo, push + gh pr create + auto-merge
```

## Modelo de confianza

**La garantía dura es la separación de credenciales.** Un agente que corre con tu mismo usuario del sistema y tiene shell puede, en último término, esquivar cualquier guard basado en patrones (`sh script.sh`). Por eso lo que mergea corre donde el agente no llega:

- **Outer loop y ship en CI** (`ws-loop.yml`): el meta-repo se clona limpio desde origin, ws re-verifica y re-juzga en su propio proceso, y el token con permiso de push y merge (`WS_REPOS_TOKEN`) solo existe en ese job. Los agentes (`claude -p`) corren dentro del job, pero los hooks los limitan y ningún resultado suyo se acepta sin re-ejecutarlo.
- **En los repos de proyecto**: protección de rama con checks requeridos y auto-merge solo para ese token. `ws ship` ata el merge al commit exacto que pasó el gate (`--match-head-commit`), así que un push posterior al PR no se mergea solo.
- **En local**, si quieres la misma garantía, corre los agentes como otro usuario o en un contenedor (devcontainer) sin tu token de GitHub. Si no, los hooks son una barrera de mejor esfuerzo, y la última palabra la tiene el `ws ship` que corres tú.

Lo que ws impone en cualquier caso:

- **El PASS que mergea lo produce el proceso que mergea**: `ws ship` no confía en la evidencia ni en los veredictos guardados en disco. Antes de abrir PRs:
  1. Crea un **worktree limpio de exactamente el commit que va a pushear** (`projects/.ws-clean-<nombre>`). Ahí corre el `setup` del proyecto (p. ej. `npm ci`), reglas, checks, criterios de aceptación y verify. Un archivo ignorado, excluido (`.git/info/exclude`) o sin commitear no puede hacer pasar un cambio.
  2. Vuelve a correr `ws verify` y lanza un juez ciego nuevo.

  No existe `ws judge record`. `ws gate` es solo un diagnóstico.
- **Credenciales fuera del alcance del código que escriben los agentes**: los agentes (`agent.implement`, `agent.judge`) y todo lo que ejecuta código de los proyectos (checks, aceptación, verify, la app, fuzz) corren con un entorno sin tokens ni secretos (`*TOKEN*`, `*SECRET*`, `GH_*`, `GITHUB_*`, `GIT_CONFIG_*`, `SSH_AUTH_SOCK`, ...). Se conservan `ANTHROPIC_*` y la configuración de proveedor de Claude Code. Los `git` que corre ws desactivan los hooks de git de los repos y el hook PreToolUse bloquea escrituras en `.git/`. La plantilla de CI pasa el token solo al proceso `ws` por entorno, nunca en un gitconfig.
- **Auto-merge solo con red de seguridad**: se activa únicamente si la rama base del proyecto tiene checks requeridos (si no, el PR queda para revisión humana) y queda atado al commit verificado (`--match-head-commit`).
- **La iniciativa está commiteada**: `ws initiative new` commitea `initiative.yaml` y `requirement.md` en el meta-repo. Si la crea un agente, no se commitea y queda con `source: agent`: un humano la revisa y la commitea. Desde una sesión de agente no se permite `--auto`. Gate y juez exigen que el requerimiento y la especificación (proyectos, criterios de aceptación, lock, reaperturas) sean idénticos a lo commiteado. Editarlos con cualquier herramienta, o un `ws initiative lock|reopen` que no commiteó un humano, deja el gate cerrado. Los agentes no pueden commitear: el hook bloquea `git commit/push/add/reset/...` y `.claude/settings.json` los deniega.
- **Configuración protegida**: los agentes no pueden tocar `ws.yaml`, las reglas existentes, `verify/`, `.claude/`, `.github/`, `AGENTS.md`/`CLAUDE.md` de la raíz, los requerimientos, la evidencia ni los veredictos. La protección cubre Edit/Write sin distinguir mayúsculas y comandos Bash que escriben en esas rutas, resueltas contra el cwd. El gate exige que esa configuración esté commiteada y cada veredicto guarda su hash. Las reglas nuevas y sus fixtures sí se pueden crear (`/correct`); un humano las commitea.
- **Privilegios**: `ws ship`, `ws loop`, `ws initiative lock` y `ws initiative reopen` se niegan a correr en una sesión de agente (`CLAUDECODE`/`WS_ROLE`) y el hook los bloquea en Bash. Si un agente lo logra por otra vía, el cambio queda sin commitear y el gate sigue cerrado.
- **Evidencia y veredicto caducan solos**: se ligan al fingerprint de cada proyecto (HEAD + diff + untracked), y el veredicto también al requerimiento, a los criterios y a la configuración protegida. `evidence.json` se contrasta con el disco: archivos exactos, incluido `output.log`, y hashes.
- **Juez ciego**: el paquete trae solo el requerimiento, el diff y los comandos. Mientras juzga:
  - Los veredictos, la evidencia y el estado previos se cifran (AES-256-GCM, clave aleatoria) y el texto plano se borra.
  - `.ws/judge.lock` evita que otro comando `ws` concurrente los restaure o que arranquen dos jueces. Si el juez muere, el siguiente comando detecta el lock huérfano y restaura.
  - La evidencia del juez anterior (`.ws/judge-evidence`) se borra en cada ronda.
  - Con `WS_ROLE=judge`, los hooks lo confinan al código de los proyectos y le bloquean la historia git del meta-repo.
  - El veredicto por defecto es FAIL: falta `VERDICT:` válido, hay eco de la plantilla, hay PASS sin `EVIDENCE`, el juez falló o hizo timeout, o algo cambió mientras juzgaba.
- **Tres FAIL → needs-human**: no se lanzan más jueces. Un humano corrige, corre `ws initiative reopen <id>` (archiva los veredictos, no los borra) y commitea la reapertura.
- **Auto-merge solo con evidencia más allá del juez**: cada proyecto cambiado necesita evidencia runtime (`verify`) o criterios de aceptación deterministas (`--accept`). Sin eso, `ws ship --auto-merge` abre el PR para revisión humana y no activa el auto-merge.
- **Criterios de aceptación deterministas**: `--accept proyecto=comando` declara comandos que deben salir con exit 0. Las iniciativas de fuzz llevan la reproducción como criterio, con la semilla fijada, así que un "fix" que no la hace pasar ni llega al juez. Mientras el PR del fix no esté mergeado, la misma falla no abre otra iniciativa. Si reaparece después del merge, es una regresión.
- **Verify honesto**: si algo ya responde en `ready_url` antes de arrancar, falla. Si el servidor muere durante la verificación, también falla. Los dependientes se verifican en su rama base y al terminar se mata el árbol de procesos completo (`taskkill /T /F` en Windows).
- **La evidencia llega al PR**: `ws ship` commitea y pushea `initiatives/<id>` al meta-repo, y cada PR enlaza los archivos y embebe las capturas.
- **Windows**: los comandos se pasan a `cmd.exe /d /s /c "..."` sin re-escapar las comillas. Los requerimientos se comparan y se hashean sin distinguir CRLF/LF, y `ws init` escribe `.gitattributes` con `eol=lf`. CI en Linux, macOS y Windows; en Windows, `TestPortableFlow` y `TestPortableVerifyShipLoop` recorren el shell, hooks, juez, gate, verify (arranque y cierre del servidor), ship con checkout limpio y el outer loop completo.

## Reglas (corrección → check)

```bash
ws rule new no-use-effect --kind forbid --include 'src/**/*.{ts,tsx}' --exclude 'src/framework/**' \
  --pattern '\buseEffect\s*\(' --message 'Usa useSubscription/useQuery de src/framework.'
# agrega rules/no-use-effect/fixtures/bad/src/a.tsx y fixtures/good/src/a.tsx
ws rule test
ws check --layer rules          # violaciones existentes: límpialas también
```

- `forbid`: regex multilínea prohibida en los archivos del scope.
- `boundary`: imports prohibidos (Go, JS/TS, Python), comparados contra el specifier y contra la ruta relativa resuelta.
- Una regla sin fixtures `bad` (que la violen) y `good` (que no) hace fallar `ws rule test` y `ws check`.

## Outer loop

```bash
ws fuzz                         # corre los fuzz de ws.yaml; cada falla nueva (deduplicada) abre una iniciativa auto
ws loop --auto-merge            # base limpia → sync → fuzz → por iniciativa auto:
                                #   implementador (agent.implement, ≤3 intentos hasta checks+aceptación+verify verdes)
                                #   → commit → juez ciego (agent.judge, ≤3 rondas) → ship (re-verifica) → PR con auto-merge
```

Fuzzers:

- **Cualquier comando** (fuzzing nativo de Go, property tests, etc.): exit distinto de 0 es un hallazgo.
- **UI "como usuario"**: `verify/fuzz.mjs` con `server: true` levanta la app con la config de `verify` y la recorre al azar con Playwright. Hace clicks, llena campos con valores borde (vacío, 5000 caracteres, unicode, inyección), Enter, back y reload. Falla ante excepciones, `console.error`, HTTP 5xx o crash.
  - La semilla se imprime como `WS_REPRO_ENV: WS_FUZZ_SEED=<n>` y queda fijada en el criterio de aceptación del fix.
  - Exit 2 significa que el propio fuzzer falló, y entonces no se abre ninguna iniciativa.

```yaml
    fuzz:
      - name: ui
        server: true
        run: node ../../verify/fuzz.mjs
```

`agent.implement` y `agent.judge` reciben el prompt por stdin (por defecto `claude -p ...`). En CI, `ws-loop.yml` corre ante un `repository_dispatch: release` de cualquier proyecto, a diario o a mano, y commitea iniciativas, evidencia y veredictos al meta-repo.

## Desarrollo

```bash
go test ./...            # unit + e2e con repos git reales, agentes y gh simulados
go test -race ./...
```
