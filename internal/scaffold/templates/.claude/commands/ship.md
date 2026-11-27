---
description: Revisa el gate de una iniciativa y le indica al humano cómo shipear (los agentes no shipean)
argument-hint: <id de iniciativa>
---

1. Corre `ws gate $ARGUMENTS`. Si falla, muestra los motivos y detente: no intentes saltarte el gate.
2. Si el gate está abierto, NO ejecutes `ws ship`: está bloqueado para agentes a propósito. Dile al usuario que lo corra él en su terminal:
   `ws ship $ARGUMENTS` (o `ws ship $ARGUMENTS --auto-merge`). Ship vuelve a verificar y lanza un juez ciego nuevo en su propio proceso; si pasa, publica la evidencia en el meta-repo y abre un PR por proyecto.
