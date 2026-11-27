# Reglas del workspace

Cada archivo `rules/<id>.yaml` es una corrección convertida en check determinista. Corren en `ws check`, en el hook PostToolUse (al editar un archivo) y en CI.

- `kind: forbid` — `pattern` (regex, modo multilínea) prohibido en los archivos de `include` (menos `exclude`).
- `kind: boundary` — `imports` (regex) prohibidos como import en Go, JS/TS o Python. Se comparan contra el specifier tal cual y, si es relativo (`./`, `../`), contra la ruta resuelta desde la raíz del proyecto.
- `projects` limita la regla a ciertos proyectos (vacío = todos).
- `message` es lo que lee el agente cuando la viola: di cómo arreglar la causa raíz.

Cada regla necesita fixtures en `rules/<id>/fixtures/bad/` (deben violarla) y `rules/<id>/fixtures/good/` (no deben). `ws rule test` lo exige: una regla sin prueba no cuenta.

No hay comentarios de supresión inline, a propósito. Las excepciones viven en `exclude` y solo un humano edita reglas existentes (el hook PreToolUse lo bloquea para agentes).

Ejemplos listos para copiar en `docs/rule-examples/`.
