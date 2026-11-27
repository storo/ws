# Workspace {{NAME}}

Meta-repo que orquesta varios proyectos (`projects/*`, cada uno con su repo). La calidad la imponen el código y las herramientas, no este archivo: si una instrucción importa, es una regla o un check.

## Cómo trabajar

1. Todo trabajo parte de una iniciativa: `initiatives/<id>/requirement.md` (requerimiento verbatim + criterios de aceptación). `ws initiative start <id>` crea la rama `ws/<id>` en los proyectos afectados.
2. Mira `ws graph` antes de tocar un proyecto del que otros dependen: `ws affected` te dice qué más tienes que verificar.
3. Antes de terminar: `ws check --initiative <id>` y `ws verify <id>`. El hook de Stop no te deja terminar con checks en rojo.
4. No declares el trabajo correcto. Lo decide un juez ciego (`/judge <id>`).

## Prohibido

- Editar `rules/*.yaml` existentes, `ws.yaml`, `.claude/`, verdicts o evidencia (los hooks lo bloquean).
- Comentarios que justifican un atajo. Si algo necesita explicación, es una regla o un cambio de API.
- Copiar un patrón solo porque ya existe en el código: si viola una regla, arréglalo también.
