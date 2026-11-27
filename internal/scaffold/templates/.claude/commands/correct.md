---
description: Convierte una corrección hecha al agente en un check determinista (regla con fixtures), no en más prosa
argument-hint: <qué hizo mal el agente>
---

Corrección del usuario: $ARGUMENTS

Principio: cada corrección se vuelve un check reproducible. Una línea más en AGENTS.md no detiene el próximo cambio; una regla sí.

1. Decide la capa más barata que lo impide, en este orden:
   a. Cambio de API/arquitectura que haga imposible escribir el error (propónselo al usuario si es grande).
   b. Regla `forbid` (patrón prohibido) o `boundary` (import prohibido entre módulos) del workspace.
   c. Check estático del proyecto (lint/tipos/test) en ws.yaml — esto lo edita el humano.
2. Para una regla: `ws rule new <id> --kind forbid|boundary --include '<globs>' [--exclude ...] [--projects ...] --pattern '<regex>' | --imports '<regex>' --message '<cómo arreglar la causa raíz>'`.
   El `message` es lo que leerá el próximo agente: debe decir qué hacer en vez de eso.
3. Crea al menos un archivo en `rules/<id>/fixtures/bad/` que viole la regla y uno en `fixtures/good/` que no, con rutas que calcen con `include`.
4. Corre `ws rule test` hasta que pase, y luego `ws check --layer rules` para ver las violaciones existentes en el código: arréglalas también (el agente copia lo que ya existe).
5. Muestra al usuario la regla, los fixtures y cuántas violaciones existentes quedaron corregidas.
