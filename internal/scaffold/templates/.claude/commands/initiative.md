---
description: Crea una iniciativa (requerimiento verbatim + criterios de aceptación) que puede cruzar varios proyectos
argument-hint: <título> | <proyectos separados por coma>
---

El usuario quiere una iniciativa nueva: $ARGUMENTS

1. Si faltan el título o los proyectos, pregúntalos. Revisa `ws graph` para proponer proyectos afectados.
2. Pide (o toma del mensaje) el requerimiento EXACTO como lo escribe el usuario. No lo reescribas: el juez ciego lo recibirá verbatim.
3. Propón criterios de aceptación observables (un comando, una pantalla, un dato) y confírmalos con el usuario.
4. Guarda el requerimiento en un archivo temporal y corre:
   `ws initiative new "<título>" --projects <a,b> --requirement-file <archivo>`
5. Corre `ws initiative start <id>` y muestra el id y la rama creada.
