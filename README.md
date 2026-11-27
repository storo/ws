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

Garantías:

- **El PASS que mergea lo produce el proceso que mergea**: `ws ship` (que corre el humano o el outer loop, nunca un agente) no confía en la evidencia ni en los veredictos guardados en disco, porque cualquier archivo puede falsificarlo un agente con shell. Antes de abrir PRs re-ejecuta las reglas, los checks y los criterios de aceptación, vuelve a correr `ws verify` y lanza un juez ciego nuevo en su propio proceso. No existe `ws judge record`: los veredictos solo los registra `ws judge run`. `ws gate` es un diagnóstico de lo registrado.
- **Los agentes no shipean ni reabren**: `ws ship`, `ws loop`, `ws initiative lock` y `ws initiative reopen` se niegan a correr en una sesión de agente (`CLAUDECODE`/`WS_ROLE`). El hook PreToolUse los bloquea también vía Bash (incluido `$(which ws) ship`), y `.claude/settings.json` deniega `git commit/push/add/reset`, `gh pr create/merge` y esos comandos.
- **La configuración que define la calidad no se debilita en silencio**: los agentes no pueden tocar `ws.yaml`, las reglas existentes, `verify/`, `.claude/`, `.github/`, `AGENTS.md`/`CLAUDE.md` de la raíz, los requerimientos, la evidencia ni los veredictos. La protección cubre Edit/Write sin distinguir mayúsculas (Windows/macOS) y comandos Bash que escriben en esas rutas, resueltas contra el cwd: el código dentro de `projects/` nunca cuenta como configuración. El gate exige además que esa configuración esté commiteada en el meta-repo, y cada veredicto guarda su hash. Las reglas nuevas y sus fixtures sí se pueden crear (`/correct`); un humano las commitea.
- **Requerimiento fijo**: `requirement.md` queda fijado (hash en `initiative.yaml`) al crear la iniciativa con `--requirement-file`, o con `ws initiative lock` después de que un humano lo escriba. Si cambia, no se puede juzgar y el gate se cierra.
- **Evidencia y veredicto caducan solos**: se ligan al fingerprint (HEAD + diff + untracked) de cada proyecto, y el veredicto también al requerimiento, a los criterios de aceptación y a la configuración protegida. `evidence.json` se contrasta con el disco: los archivos deben coincidir exactamente, incluido `output.log`, y con los mismos hashes.
- **Juez ciego**: el paquete trae solo el requerimiento, el diff y los comandos. Mientras juzga, los veredictos, la evidencia y el estado previos se **cifran** (AES-256-GCM, clave aleatoria) y el texto plano se borra; un `grep -r` o un `find -exec cat` solo ve bytes cifrados. Si algo se interrumpe, el próximo comando `ws` restaura. Con `WS_ROLE=judge`, los hooks lo confinan al código de los proyectos y a su propia evidencia (`.ws/judge-evidence/`), y le bloquean la historia git del meta-repo. El veredicto por defecto es FAIL: falta un `VERDICT:` válido, hay eco de la plantilla, hay PASS sin `EVIDENCE`, el juez falló o hizo timeout, o algo cambió mientras juzgaba.
- **Tres FAIL → needs-human**: no se lanzan más jueces. Un humano corrige y corre `ws initiative reopen <id>`, que archiva los veredictos (no los borra) y reinicia las rondas.
- **Criterios de aceptación deterministas**: `--accept proyecto=comando` declara comandos que deben salir con exit 0. Las iniciativas de fuzz llevan la reproducción como criterio, así que un "fix" que no la hace pasar ni siquiera llega al juez. Mientras el PR del fix no esté mergeado (según `gh pr view`), la misma falla no abre otra iniciativa. Si reaparece después del merge, es una regresión y abre una nueva.
- **Verify honesto**: si algo ya responde en `ready_url` antes de arrancar, falla. Si el servidor muere durante la verificación, falla. Los dependientes se verifican en su rama base. Al terminar, mata el árbol de procesos completo (`taskkill /T /F` en Windows).
- **La evidencia llega al PR**: `ws ship` commitea y pushea `initiatives/<id>` (requerimiento, evidencia, veredictos y luego el estado shipped con las URLs de los PRs) al meta-repo, y cada PR enlaza los archivos y embebe las capturas.
- **Windows**: los comandos se pasan a `cmd.exe /d /s /c "..."` sin re-escapar las comillas. CI corre en Linux, macOS y Windows (`TestPortableFlow` ejercita el shell, hooks, juez y gate en las tres).

Límites conocidos: el guard de Bash de los hooks es de mejor esfuerzo (con shell y el mismo usuario del sistema siempre se puede ofuscar un comando). Lo que no depende de eso es que `ws ship` re-verifica y re-juzga en su propio proceso.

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
ws fuzz                         # corre fuzz de ws.yaml; cada falla nueva (deduplicada) abre una iniciativa auto
ws loop --auto-merge            # base limpia → sync → fuzz → por iniciativa auto:
                                #   implementador (agent.implement, ≤3 intentos hasta checks+verify verdes)
                                #   → commit → juez ciego (agent.judge, ≤3 rondas) → gate → PR con auto-merge
```

`agent.implement` y `agent.judge` reciben el prompt por stdin (por defecto `claude -p ...`). En CI, `ws-loop.yml` corre ante un `repository_dispatch: release` de cualquier proyecto, a diario o a mano, y commitea iniciativas, evidencia y veredictos al meta-repo.

## Desarrollo

```bash
go test ./...            # unit + e2e con repos git reales, agentes y gh simulados
go test -race ./...
```
