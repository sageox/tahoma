---
aliases:
  primary:
    - "{persona} imports an invalid folder with an {badkey} key"
---

# Business action: Import an invalid coworker folder into New coworker dialog

**Actor:** Olivia · **Goal:** import a folder whose `tahoma.json` has an unrecognised key to verify refusal preserves prior state

## Steps
1. Select a folder whose `tahoma.json` contains an invalid key (such as `"argſ"`).

```yaml runspec=primary
version: 2
source:
  kind: action
  id: import-invalid-coworker-folder
operations:
  - call:
      surface: web
      module: dashboard
      verb: importFolderInNewDialog
    body:
      invalidKey: $BADKEY
    assert:
      - expr: ".data.invalidKey == $BADKEY"
        check: attempted importing the folder with the invalid key
    exports:
      INVALID_KEY: ".data.invalidKey"
```
