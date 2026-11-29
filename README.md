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

Proyectos con dependencias que no viven en git (p. ej. `node_modules`) declaran `setup` en `ws.yaml`. `ws sync` lo corre una vez por clon (marca en `.git`), `check/verify/gate/fuzz/loop` lo garantizan antes de ejecutarse y el checkout limpio de `ws ship` lo corre de nuevo antes de los checks:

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
ws ship <id> --auto-merge       # (humano) fija SHAs, verifica checkout limpio del alcance, juez nuevo, push de esos SHAs + PRs enlazados
ws ship <id> --export DIR       # igual, pero sin tocar GitHub: exporta SHAs aprobados (bundles) para un job de publicación aislado
ws publish DIR [--auto-merge]  # (job con token de escritura) pushea los SHAs aprobados y abre los PRs; no ejecuta código de proyectos
ws publish --continue           # activa el auto-merge de cada PR cuando ya se mergearon los PRs de los que depende
```

Un cambio compatible entre dos repos (p. ej. `lib` publica algo y `api` lo consume) es **una iniciativa con dos PRs enlazados**, cada uno con su evidencia. Se mergean en orden de dependencias: solo los PRs sin prerrequisitos dentro de la iniciativa reciben auto-merge al publicarse; los dependientes quedan en espera (`ws publish --continue`, que el workflow de CI corre en cada pasada) hasta que sus prerrequisitos estén mergeados, y se bloquean para un humano si alguno se cerró sin mergear.

## Modelo de confianza

**La garantía dura es la separación de credenciales.** Un agente que corre con tu mismo usuario del sistema y tiene shell puede, en último término, esquivar cualquier guard basado en patrones (`sh script.sh`). Por eso lo que mergea corre donde el agente no llega:

- **Outer loop en CI, en dos jobs** (`ws-loop.yml`):
  - `evaluate` corre los agentes y el código de los proyectos (checks, verify, fuzz) con **solo lectura** (`WS_READ_TOKEN`). `ws loop --export` re-verifica y re-juzga en su propio proceso y deja como único resultado los SHAs aprobados, sus bundles y los registros de iniciativa.
  - `publish` tiene el token de push/PR/merge (`WS_REPOS_TOKEN`) pero **no ejecuta agentes, node ni código de ningún proyecto**: `ws publish` empuja exactamente esos SHAs y abre los PRs. Del artefacto solo toma SHAs y registros; nada de lo que decide el destino o la política:
    - Repos, rama base y evidencia salen de su propio `ws.yaml`; la rama es siempre `ws/<id>` y nunca puede ser la base.
    - Cada SHA debe descender de la rama base real del repo (se lee de origin) y añadir commits.
    - Si una aprobación falla, las demás se publican igual, el error se informa al final y los registros ya importados se commitean (los pasos siguientes del workflow corren con `if: always()`).
    - El auto-merge lo decide el job (`--auto-merge`) y solo aplica a proyectos con `verify` en su propio `ws.yaml`. Esto es más estricto que `ws ship` local, donde también cuentan los criterios de aceptación deterministas, porque el job de publicación no puede confiar en los criterios que trae el artefacto.
    - Un SHA que toca `.github/` (o CI de GitLab) no se publica sin supervisión: lo revisa un humano con `ws ship` local.
    - **Aprobaciones firmadas.** Si existe el secreto `WS_APPROVAL_KEY`, `ws ship/loop --export` firma `approval.json` (HMAC-SHA256, `approval.sig`) y `ws publish` verifica la firma con el mismo secreto: una firma inválida se rechaza y una aprobación sin firmar abre los PRs **sin auto-merge**, para revisión humana. ws lee la clave solo de su propio entorno: no se pasa a agentes ni a código de proyectos, y en Linux el proceso es no-volcable. Con esto un artefacto manipulado por código evaluado no puede activar auto-merge salvo que lea la clave. Si el job de publicación tiene la clave, un `approval.sig` ausente también se rechaza (no se puede degradar una aprobación firmada quitando la firma). Si una publicación falla, la iniciativa vuelve a `in-progress`. El método de merge se elige con `WS_MERGE_METHOD` (`squash`|`merge`|`rebase`); el orden entre repos usa la evidencia registrada al publicar. El job `publish` exige la variable de repo `WS_REF`; `ws-loop.yml` usa grupos de concurrencia separados para `merged`. Al importar registros de iniciativas desde el artefacto, `ws publish` descarta `prs`, `shas`, `merge`, `evidence` y el estado `shipped`: ese estado solo lo escribe el job de publicación (un registro forjado no puede dirigir `--continue`). El auto-merge es opt-in en el workflow (input `auto_merge` o variable de repo `WS_AUTO_MERGE=true`) y exige el secreto `WS_APPROVAL_KEY`. Los comandos git de ws se ejecutan con el entorno reducido a lo que necesitan (sin `WS_APPROVAL_KEY` ni claves de API; sin ningún credencial salvo en fetch/push/clone), para que un `.git/config` de un proyecto (filtros, `diff.external`…) no pueda leerlos. `ws publish` rechaza aprobaciones sin firmar salvo `WS_ALLOW_UNSIGNED=1` (entonces sin auto-merge), y la plantilla exige `WS_APPROVAL_KEY` en el job de publicación. La plantilla lanza `exec ws loop`, de modo que la clave de firma solo vive en el entorno de ws (no volcable en Linux) y no en el de un shell padre legible por código de proyectos; aun así, la firma presupone que ese código no puede leer el entorno del runner, por lo que para auto-merge conviene proteger el job `publish` con un Environment de GitHub con revisores. El checkout limpio copia (no enlaza) `verify/`, `rules/` y demás configuración del meta-repo, salvo `node_modules`; el guard de CI detecta también renombres desde `.github/`. Un fuzzer solo declara hallazgo con una línea que empiece por `WS_FINDING:`. Los registros de iniciativas (`_initiatives`) viajan con un digest firmado (`_initiatives.sig`) y el registro de cada aprobación va cubierto por la firma de `approval.json`: `ws publish` verifica todo antes de escribir en el meta-repo, y un artefacto sin firma válida no puede crear ni modificar iniciativas (con `WS_ALLOW_UNSIGNED=1` solo publica iniciativas que ya están commiteadas). Al abrir los PRs se guardan repo, base, SHA y dependencias de cada uno, y el progreso se persiste antes de habilitar ningún merge; `--continue` solo considera cumplido un prerrequisito si el PR figura MERGED con el SHA aprobado sobre la base registrada, y un PR abierto con otra base no se reutiliza. El código de proyectos (setup, checks, verify, fuzzers) no recibe las credenciales del agente (`ANTHROPIC_*`); `ws-check.yml` resuelve los repos desde el `ws.yaml` de la rama base en PRs. `setup` se ejecuta solo para los proyectos del alcance del comando y la marca guarda el último fingerprint exitoso (volver a un lockfile anterior reinstala). `ws sync` y `ws ship` rechazan un checkout cuyo origin no es el repo declarado, y los repos acompañantes deben coincidir con `origin/<base>` recién traído. `ws publish` ya no importa especificaciones desde el artefacto: de una iniciativa ya commiteada toma solo veredictos, evidencia y un estado acotado (nunca `shipped`, ni salir de `needs-human`); la especificación (requerimiento, `accept`, proyectos, `auto`, `source`) queda como está en el meta-repo. Lo mismo vale para el registro que acompaña a cada aprobación, aunque esté firmado: la firma prueba la procedencia, no la legitimidad; una aprobación no puede crear una iniciativa ni reescribir su especificación. Una iniciativa nueva (un hallazgo del fuzzer) llega como **PR de revisión al meta-repo** (rama `ws/finding-*`, especificación saneada) y el loop solo la trabaja cuando un humano lo mergea; la guarda «especificación en el upstream» aplica también a los hallazgos del fuzzer. Un `git`/`gh` sin origin en el meta-repo no puede proponer: el hallazgo queda sin publicar. Límites de seguridad que conviene conocer: (a) en runners de GitHub el usuario tiene `sudo` sin contraseña, así que código de proyecto malicioso en el job `evaluate` podría leer el entorno de ws pese a `exec`, al proceso no volcable y al filtrado de variables; la protección fuerte es un Environment con revisores obligatorios en el job `publish` y protección de ramas con checks requeridos; (b) los comandos git/gh que ws ejecuta contra repos de proyectos reciben solo las credenciales de red que necesitan y `GIT_SSH_COMMAND=ssh` (para que un `core.sshCommand` del repo no las reciba), pero un `credential.helper` del `.git/config` del proyecto no se puede neutralizar sin romper los helpers del usuario. El loop no se detiene por un proyecto ajeno con `setup` o `sync` rotos; el `setup` cubre el alcance y sus upstream. Una publicación interrumpida se reanuda: cada PR se registra al crearse, el progreso se commitea en el meta-repo antes de armar ningún merge, y los PRs ya mergeados con el mismo SHA se conservan. Límite conocido: en el checkout limpio, un directorio de primer nivel que contiene un proyecto (p. ej. `apps/`) no se enlaza entero; el orden de merge se calcula entre los proyectos de una misma iniciativa, no entre iniciativas distintas. `fuzz.mjs` sale con 1 solo si encontró fallos reales y con 2 ante errores propios (fuzzer roto, no hallazgo).
    - Un PR cerrado o mergeado de la misma rama nunca se reutiliza (se abre uno nuevo), y si activar auto-merge falla, se desactiva el que ya estaba activado y se guarda el registro de los PRs creados.
    - Límite honesto: quien corre agentes y código de proyecto (`evaluate`) también produce los SHAs y los registros. `publish` no puede probar que la aprobación sea genuina sin volver a ejecutar ese código con el token. Lo que impide que un `evaluate` comprometido mergee commits arbitrarios es la protección de rama de cada repo (checks requeridos, revisión), nunca ws; por eso el auto-merge exige checks requeridos y `verify` en el `ws.yaml` del job de publicación.
    - Solo se importan `initiative.yaml`, `requirement.md`, `verdicts/` y `evidence/` de ids válidos; el requerimiento de una iniciativa ya existente no puede cambiar. El código evaluado nunca comparte proceso, entorno ni runner con el token de escritura.
  - `ws-check.yml` (corre sobre PRs y ejecuta código de proyectos) usa también solo `WS_READ_TOKEN`.
  - Como defensa adicional, en Linux el proceso `ws` se marca no-volcable (`PR_SET_DUMPABLE=0`) para que el código hijo del mismo usuario no pueda leer su entorno por `/proc/<pid>/environ`. No cubre macOS ni Windows: allí la garantía es la separación de jobs.
- **En los repos de proyecto**: protección de rama con checks requeridos y auto-merge solo para ese token. `ws ship` ata el merge al commit exacto que pasó el gate (`--match-head-commit`), así que un push posterior al PR no se mergea solo.
- **En local**, si quieres la misma garantía, corre los agentes como otro usuario o en un contenedor (devcontainer) sin tu token de GitHub. Si no, los hooks son una barrera de mejor esfuerzo, y la última palabra la tiene el `ws ship` que corres tú.

Lo que ws impone en cualquier caso:

- **El PASS que mergea lo produce el proceso que mergea**: `ws ship` no confía en la evidencia ni en los veredictos guardados en disco. Antes de abrir PRs:
  1. **Fija los SHAs**: captura el HEAD de cada proyecto del alcance al empezar. Esos mismos valores se verifican, se juzgan, se publican (`git push origin <sha>:refs/heads/<rama>`) y autorizan el merge (`--match-head-commit <sha>`). Si algún HEAD se mueve durante el proceso, ship se niega.
  2. Arma un **checkout limpio de todo el conjunto de repos del alcance** (los proyectos de la iniciativa y sus dependientes, cada uno en su SHA y con las mismas rutas relativas, para que `../lib` resuelva igual que en tu máquina). Incluye también los proyectos de los que dependen (`depends_on`), que se checkoutean sin chequearse. Corre primero el `setup` de cada proyecto (p. ej. `npm ci`) y luego reglas, checks, criterios de aceptación y verify. Un archivo ignorado, excluido (`.git/info/exclude`) o sin commitear no puede hacer pasar un cambio, y un clon recién hecho no necesita `setup` previo.
  3. La evidencia de ese checkout limpio es la que queda registrada, y lanza un juez ciego nuevo.

  No existe `ws judge record`. `ws gate` es solo un diagnóstico.
- **Credenciales fuera del alcance del código que escriben los agentes**: los agentes (`agent.implement`, `agent.judge`) y todo lo que ejecuta código de los proyectos (checks, aceptación, verify, la app, fuzz) corren con un entorno sin tokens ni secretos (`*TOKEN*`, `*SECRET*`, `GH_*`, `GITHUB_*`, `GIT_CONFIG_*`, `SSH_AUTH_SOCK`, ...). Se conservan `ANTHROPIC_*` y la configuración de proveedor de Claude Code. Los `git` que corre ws desactivan los hooks de git de los repos y el hook PreToolUse bloquea escrituras en `.git/`. La plantilla de CI pasa el token solo al proceso `ws` por entorno, nunca en un gitconfig.
- **Auto-merge solo con red de seguridad**: se activa únicamente si la rama base del proyecto tiene checks requeridos (si no, el PR queda para revisión humana), queda atado al commit verificado (`--match-head-commit`) y se habilita solo después de que todos los PRs de la iniciativa existan y estén enlazados entre sí, en orden de dependencias.
- **La iniciativa está commiteada**: `ws initiative new` commitea `initiative.yaml` y `requirement.md` en el meta-repo. Si la crea un agente, no se commitea y queda con `source: agent`: un humano la revisa y la commitea. Desde una sesión de agente no se permite `--auto`, y el hook bloquea `ws initiative new --auto` y esconder `CLAUDECODE`/`WS_ROLE` (`env -u`, `unset`). Aunque algo de eso se saltara, `ws loop` solo implementa y mergea sin supervisión iniciativas de fuzz o cuya especificación ya esté en el upstream del meta-repo, es decir, pusheada por un humano. Gate y juez exigen que el requerimiento y la especificación (proyectos, criterios de aceptación, lock, reaperturas) sean idénticos a lo commiteado. Editarlos con cualquier herramienta, o un `ws initiative lock|reopen` que no commiteó un humano, deja el gate cerrado. Los agentes no pueden commitear: el hook bloquea `git commit/push/add/reset/...` y `.claude/settings.json` los deniega.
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

- **Cualquier comando** (fuzzing nativo de Go, property tests, etc.): declara `finding_exits: [1]` (o el código que use tu herramienta) o imprime `WS_FINDING: ...`; sin una de las dos, un exit distinto de 0 se trata como fallo del fuzzer y no abre iniciativa.
- **UI "como usuario"**: `verify/fuzz.mjs` con `server: true` levanta la app con la config de `verify` y la recorre al azar con Playwright. Hace clicks, llena campos con valores borde (vacío, 5000 caracteres, unicode, inyección), Enter, back y reload. Falla ante excepciones, `console.error`, HTTP 5xx o crash.
  - La semilla se imprime como `WS_REPRO_ENV: WS_FUZZ_SEED=<n>` y queda fijada en el criterio de aceptación del fix.
  - Un hallazgo siempre se **declara**, nunca se adivina de la salida: el fuzzer imprime una línea `WS_FINDING: <qué falló>` o su código de salida está en `finding_exits` (p. ej. `[1]` para `go test -fuzz`, `[101]` para cargo). Los fuzzers `server: true` exigen la línea `WS_FINDING:` además de salir con 1 o un código listado. Todo lo demás que salga distinto de 0 (script o módulo inexistente, `npm` sin script, navegador sin instalar) es un fallo del fuzzer. Cualquier otro resultado (exit 2 del propio fuzzer, comando inexistente, kill, timeout, falta de Playwright o del navegador) no abre iniciativa; se informa al final y los demás fuzzers y las iniciativas pendientes siguen corriendo.
  - Para deduplicar usa la línea `WS_FINDING: <qué falló>`, que no depende de la semilla; otros fuzzers pueden imprimirla también.

```yaml
    fuzz:
      - name: ui
        server: true
        run: node ../../verify/fuzz.mjs
```

`agent.implement` y `agent.judge` reciben el prompt por stdin (por defecto `claude -p ...`). En CI, `ws-loop.yml` corre ante un `repository_dispatch: release` de cualquier proyecto, a diario o a mano: el job `evaluate` exporta las aprobaciones (`ws loop --export`) y el job `publish` las publica y commitea iniciativas, evidencia y veredictos al meta-repo. Secretos: `ANTHROPIC_API_KEY`, `WS_READ_TOKEN` (lectura de los repos), `WS_REPOS_TOKEN` (escritura, solo el job `publish`), `WS_DISPATCH_TOKEN`. Con auto-merge desactivado, `ws publish` abre los PRs enlazados y un humano los mergea. Los repos de proyecto pueden avisar con `repository_dispatch: merged` al mergear un PR de ws, para que `ws publish --continue` avance el orden sin esperar al cron.

## Desarrollo

```bash
go test ./...            # unit + e2e con repos git reales, agentes y gh simulados
go test -race ./...
```

### Notas de la ronda 2 del ciclo 7

- `ws publish` rechaza una aprobación firmada si un humano movió la iniciativa a `needs-human`/`shipped` en el meta-repo, o si su especificación (requerimiento + criterios de aceptación) ya no coincide con el hash que se evaluó (`Approval.Spec`).
- El fuzz del loop se calcula después del sync: un checkout fresco también corre los fuzzers.
- El filtro de entorno del código del proyecto sigue siendo una lista de nombres denegados (ahora incluye `*_PAT`, `*_JWT`, `AUTH`, `COOKIE`, `*_KEY`), no una allow-list: un secreto con un nombre inusual puede llegar al código del proyecto. Mitigación fuerte: no exponer secretos al job `evaluate`.

### Ciclo 8

- Los chequeos de `publish` (la iniciativa debe estar commiteada; no se publica una en `needs-human`/`shipped`; la spec commiteada debe coincidir con el hash evaluado) corren también para artefactos sin firmar (`WS_ALLOW_UNSIGNED=1`).
- `mergeRecordState` no escribe nada (ni veredictos ni evidencia) sobre una iniciativa `needs-human`/`shipped` ni si la spec del registro no es la commiteada.
- El filtro de entorno del código del proyecto cubre además `KEY` a secas, `*_PASS`, `*PAT`, `*JWT`, `*AUTH*`; sigue siendo una lista de nombres.

### Ciclo 8, ronda 2

- Un `needs-human` reportado por el job de evaluación (registro firmado) detiene la publicación; no se publica ni se pisa con `shipped`.
- La importación de `_initiatives` commitea solo las rutas importadas, no otros cambios locales de `initiatives/`.
- Un PR registrado solo se reutiliza si está abierto, apunta a la base registrada y su `headRefOid` es el SHA aprobado.
- El filtro de entorno ahora descarta cualquier nombre que contenga `KEY`, `PASS`, `AUTH`, `JWT`, `COOKIE` o `PAT` seguido de `_`/dígito/fin.

### Ciclo 8, ronda 3

- La guarda de cambios de CI lee el diff con `-z`: rutas no ASCII (`.github/workflows/é.yml`) ya no esquivan el rechazo.
- `publish` exige que la especificación esté commiteada tal cual (`SpecCommittedAt(HEAD)`); un registro del artefacto no se aplica sobre una spec local sin commitear, y la importación solo commitea `initiative.yaml`, `verdicts/` y `evidence/` de lo que realmente importó.
- Si alguna aprobación del artefacto falla la autenticación, no se importa ningún registro de `_initiatives`.

### Ciclo 9

- `ws publish` autentica el artefacto completo antes de importar nada: cada aprobación pasa la misma verificación (legible, bien formada, firma y digest del registro firmado). Si una falla, no se importa ningún registro de `_initiatives` y el meta-repo no cambia.
- El directorio de la iniciativa debe estar limpio (sin cambios locales ni archivos sin trackear) para que `publish` aplique un registro o la publique: así nada que commitee `publish` bajo `initiatives/<id>` viene de una edición local sin revisar.
- Una publicación fallida que devuelve la iniciativa a `in-progress` lo commitea (no deja el meta-repo sucio para el reintento).

### Ciclo 9, ronda 2

- Si una aprobación del artefacto no se autentica, `ws publish` no publica ninguna ni toca el meta-repo (el artefacto entero deja de ser confiable).
- Tras una publicación rechazada, la vuelta a `in-progress` solo se commitea si el directorio de la iniciativa estaba limpio y commiteado antes de publicar.
- Los hallazgos del fuzz nunca los commitea `ws`: en modo local quedan sin commitear hasta que un humano los revise y commitee/pushee; en modo aislado viajan en el artefacto y se convierten en un PR de revisión.
- Un artefacto sin firmar cuyo registro dice `needs-human` no se publica.

### Ciclo 9, ronda 3

- La aprobación lleva `SpecHash`: requerimiento, criterios de aceptación y todos los campos de la especificación (proyectos, título, `auto`, origen, rama, lock, reapertura). Cualquier cambio después de evaluar invalida la aprobación.
- La guarda de CI rechaza también `.github` en sí (archivo o symlink), no solo rutas bajo `.github/`.
- `publish` reemplaza `ws/<id>` con `--force-with-lease` sobre el valor leído en el remoto: una re-evaluación tras una publicación fallida (rama reconstruida desde la base) ya no queda rechazada como non-fast-forward para siempre.
- La identidad de commit (`GIT_AUTHOR_*`, `GIT_COMMITTER_*`) se conserva en los comandos git de ws; no es una credencial.
