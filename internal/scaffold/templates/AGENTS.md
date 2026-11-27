# Workspace {{NAME}}

Meta-repo que orquesta varios proyectos (`projects/*`, cada uno con su repo). La calidad la imponen el código y las herramientas, no este archivo: si una instrucción importa, es una regla o un check.

## Cómo trabajar

1. Todo trabajo parte de una iniciativa: `initiatives/<id>/requirement.md` (requerimiento verbatim + criterios de aceptación). `ws initiative start <id>` crea la rama `ws/<id>` en los proyectos afectados.
2. Mira `ws graph` antes de tocar un proyecto del que otros dependen: `ws affected` te dice qué más tienes que verificar.
3. Antes de terminar: `ws check --initiative <id>` y `ws verify <id>`. El hook de Stop no te deja terminar con checks en rojo.
4. No declares el trabajo correcto. Lo decide un juez ciego (`/judge <id>`).

## Prohibido

- Editar reglas existentes, `ws.yaml`, `verify/`, `.claude/`, verdicts o evidencia (los hooks lo bloquean, también vía Bash, y el gate exige que la configuración protegida esté commiteada y sin cambios).
- `ws ship`, `ws loop`, `ws initiative lock|reopen`, `git commit/push`: los ejecuta el humano o el outer loop, nunca un agente. Para commitear el trabajo de una iniciativa usa `ws initiative commit <id>` cuando el humano lo pida.
- Comentarios que justifican un atajo. Si algo necesita explicación, es una regla o un cambio de API.
- Copiar un patrón solo porque ya existe en el código: si viola una regla, arréglalo también.
