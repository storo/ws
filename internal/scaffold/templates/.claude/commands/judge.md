---
description: Lanza el juez ciego sobre una iniciativa (proceso nuevo, contexto limpio, sin tu resumen)
argument-hint: <id de iniciativa>
---

Iniciativa: $ARGUMENTS

No valides tú el trabajo. Tu opinión no cuenta.

1. Asegúrate de que los cambios estén commiteados en la rama de la iniciativa (`ws status`). Si hay cambios sin commitear, pide permiso al usuario y usa `ws initiative commit <id>` (no `git commit`).
2. Corre `ws judge run $ARGUMENTS` en segundo plano (puede tardar más que el límite de una llamada Bash; usa ejecución en background y espera a que termine). Esto arma el paquete ciego (requerimiento verbatim + diff + comandos), saca del workspace los veredictos y la evidencia previos, lanza un juez nuevo con `WS_ROLE=judge` y registra el veredicto. No hay forma de registrar un veredicto a mano.
3. Reporta al usuario el veredicto y la evidencia del juez tal como quedaron en el archivo que indica el comando, sin agregar tu propia narrativa.
4. Si es FAIL: corrige los DEFECTS, `ws initiative commit <id>` (con permiso del usuario) y vuelve a correr `ws judge run` (juez nuevo, sin rondas previas). Tras el tercer FAIL, ws marca la iniciativa como needs-human: detente y entrega los tres veredictos al usuario (solo él puede `ws initiative reopen` y commitear la reapertura).
