---
aliases:
  verification:
    - "{coworker} should exist with its imported config for {persona}"
---

# Verification: Created coworker exists with its imported config for Tom

## Observe (as Tom)
- `GET /api/coworkers/<id>?tab=config` returns matching `instructions`, `image`, `args`, and `setup.sh`.
- Tom's freshly loaded sidebar lists the new coworker.

## Turns red when
- Creating the coworker dropped imported `args`, `image`, or `setup.sh`, or the new coworker is absent for Tom.

```yaml runspec=verification
version: 2
source:
  kind: verification
  id: coworker-imported-for-tom
operations:
  - call:
      surface: api
      module: tahoma
      verb: coworkerState
    body:
      persona: $PERSONA
      coworker: $COWORKER
      instructionsFor: $COWORKER
      image: "ghcr.io/example/agent:1"
      args:
        - "echo ok"
      setup: |
        #!/bin/sh
        echo installing-tools
    assert:
      - expr: ".data.exists == true"
        check: tahoma API has the newly created coworker for Tom
      - expr: ".data.matchesConfig == true"
        check: the coworker saved its imported instructions, image, args, and setup.sh
  - call:
      surface: web
      module: dashboard
      verb: coworkerInSidebar
    body:
      coworker: $COWORKER
    assert:
      - expr: ".data.listed == true"
        check: Tom's fresh sidebar lists the newly created coworker
```
