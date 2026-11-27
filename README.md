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
cd verify && npm install && npx playwright install chromium   # verificación web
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
ws initiative new "Login SSO" --projects api,web --requirement-file req.md   # requerimiento verbatim + criterios
ws initiative start <id>        # rama ws/<id> en cada proyecto (sin tracking de main)
claude                          # el agente trabaja; hooks aplican reglas y bloquean el Stop en rojo
ws check --initiative <id>      # rules + static en proyectos de la iniciativa y sus dependientes
ws initiative commit <id>       # lo juzgado tiene que ser exactamente lo que se mergea
ws verify <id>                  # evidencia en initiatives/<id>/evidence, ligada al fingerprint del código
ws judge run <id>               # juez nuevo (WS_ROLE=judge): solo requerimiento + diff + comandos
ws gate <id>                    # checks verdes + evidencia vigente y sin alterar + PASS sobre el código actual
ws ship <id> --auto-merge       # push + gh pr create + gh pr merge --auto, dependencias primero
```

Garantías:

- **La evidencia y el veredicto caducan solos**: ambos guardan el fingerprint (HEAD + diff + untracked) de cada proyecto; cualquier cambio posterior los invalida. Si un archivo de evidencia se modifica, el hash no calza y el gate se cierra.
- **Juez ciego de verdad**: el paquete no incluye resúmenes, salidas de tests, evidencia ni veredictos previos; con `WS_ROLE=judge` los hooks le bloquean leer `verdicts/`, `evidence/` y `.ws/judge/`; su propio `ws verify` escribe en `.ws/judge-evidence/`. El veredicto por defecto es FAIL: una salida sin `VERDICT:` válido, con eco de la plantilla o un PASS sin `EVIDENCE` cuentan como FAIL. Si el código cambia mientras juzga, el PASS se degrada a FAIL.
- **Tres FAIL → needs-human**: no se lanzan más jueces y el gate queda cerrado.
- **Los agentes no pueden debilitar los checks**: `ws.yaml`, `.claude/`, reglas existentes, evidencia y veredictos están protegidos (las reglas nuevas sí se pueden crear). No hay comentarios de supresión inline.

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
