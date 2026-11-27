# La pirámide de confianza

Basado en "All Code Is Slop (Except Mine)" (Lauren Tan, AI Engineer CODE 2026). Los errores de un agente se atrapan lo más arriba posible: cada capa es más barata que la siguiente y un arreglo arriba sirve para todos los cambios futuros.

| Capa | Qué es | En este workspace |
|---|---|---|
| 1. Codebase | APIs y arquitectura donde el error no se puede escribir | refactors en los proyectos; reglas `boundary` entre módulos |
| 2. Análisis estático | lint, tipos, compilador, tests | `rules/*.yaml` (+ fixtures) y `checks` de cada proyecto en `ws.yaml` → `ws check` |
| 3. Verificación | la app corriendo, observada; formal donde vale la pena | `verify` + feature map → `ws verify` deja evidencia ligada al fingerprint del código |
| 4. Prosa | AGENTS.md, skills | `AGENTS.md` corto, `.claude/agents`, `.claude/commands` |
| 5. Revisión humana | último recurso | juez ciego (`ws judge`) + gate; el humano revisa evidencia, no diffs |

Reglas de operación:

1. **Cada corrección se vuelve un check** (`/correct`), no una línea más de prosa.
2. **Limpia los patrones viejos**: el agente copia lo que ya existe. Una regla nueva se activa con el código ya corregido.
3. **Prohíbe lo que requiere matiz** en vez de revisarlo caso a caso.
4. **Nada de comentarios que justifican atajos** (ver `docs/rule-examples/no-justifying-comments.yaml`).
5. **Gasta tokens en verificación**: runtime, tests de propiedades, fuzzing (`verify/fuzz.mjs` recorre la app como un usuario impredecible); TLA+/Lean donde el flujo lo amerite (decláralos como `checks`).
6. **Arregla el inner loop antes de automatizar el outer loop** (`ws loop`): automatizar un loop que produce slop solo produce más slop.

## Flujo

```
ws initiative new → ws initiative start → (agente implementa; hooks: post-edit reglas, stop = ws check)
  → ws initiative commit → ws verify → ws judge run (ciego, ≤3 rondas) → ws gate
  → ws ship [--auto-merge]  (humano: re-verifica y re-juzga en su propio proceso)

outer loop (CI): release → ws fuzz → iniciativa auto → implementador → juez → gate → PR con auto-merge
```
