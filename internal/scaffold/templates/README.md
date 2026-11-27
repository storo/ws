# {{NAME}}

Workspace multi-proyecto para trabajar con agentes, gobernado por `ws`. Ver `docs/pyramid.md`.

```bash
ws project add api --repo git@github.com:org/api.git --stack go --check "test=go test ./..."
ws sync                      # clona/actualiza projects/*
ws status && ws graph
ws initiative new "Login con SSO" --projects api,web --requirement-file req.md
ws initiative start <id>     # rama ws/<id> en cada proyecto
claude                       # trabaja; los hooks aplican reglas y no dejan terminar en rojo
ws initiative commit <id>
ws verify <id>               # evidencia runtime (Playwright + CDP para web)
ws judge run <id>            # juez ciego en proceso nuevo
ws gate <id>                 # diagnóstico
ws ship <id> --auto-merge    # (humano) re-verifica, juez nuevo, publica evidencia y abre PRs
```

Requisitos: Go ≥1.22, git, `gh` autenticado (para `ship`), Claude Code (`claude`), Node 22 + `cd verify && npm ci && npx playwright install chromium` para verificación web.
