---
aliases:
  primary:
    - "{persona} opens the New coworker dialog and imports a risky folder for {coworker}"
---

# Business action: Open New coworker dialog and import a risky folder

**Actor:** Olivia · **Goal:** open **+ New coworker** and import a folder containing `script` harness, `args`, `docker` sandbox, container `image`, and `setup.sh`

## Steps
1. Click **+ New coworker** and wait for deployment defaults to load.
2. Import a folder (`tahoma.json`, `AGENTS.md`, `setup.sh`) into `#n_dir`.

```yaml runspec=primary
version: 2
source:
  kind: action
  id: import-risky-coworker-folder
operations:
  - call:
      surface: web
      module: dashboard
      verb: openNewCoworkerDialog
    assert:
      - expr: ".data.open == true"
        check: the New coworker dialog is open
  - call:
      surface: web
      module: dashboard
      verb: importFolderInNewDialog
    body:
      riskyFor: $COWORKER
    assert:
      - expr: ".data.name == $COWORKER"
        check: the coworker name was imported
      - expr: ".data.harness == \"script\""
        check: the script harness was imported
      - expr: ".data.sandbox == \"docker\""
        check: the docker sandbox was imported
      - expr: ".data.image == \"ghcr.io/example/agent:1\""
        check: the container image was imported
```
