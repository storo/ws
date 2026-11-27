---
description: Pasa el gate (checks + evidencia vigente + PASS del juez) y abre PRs en cada proyecto de la iniciativa
argument-hint: <id de iniciativa> [--auto-merge]
---

1. Corre `ws gate $ARGUMENTS` (solo el id). Si falla, muestra los motivos y detente: no intentes saltarte el gate.
2. Pide confirmación explícita al usuario antes de abrir PRs (y antes de activar auto-merge).
3. Con su confirmación, corre `ws ship $ARGUMENTS` y muestra las URLs de los PRs.
