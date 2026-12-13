---
aliases:
  verification:
    - "the invalid import should be refused and keep {coworker}'s prior fields and warnings"
---

# Verification: Invalid folder import is refused without losing prior fields or warnings

## Observe
- `#n_got` reads `"That folder was not imported: …"` and names the offending key.
- `#n_name`, `#n_ins`, `#n_img`, `#n_h`, and `#n_sb` keep the previously imported coworker's values, and all three warning banners (`#n_setup_warn`, `#n_h_warn`, `#n_img_warn`) remain visible.

## Turns red when
- A failed folder import partially overwrites form fields, resets prior warnings, or accepts the unrecognised key silently.

```yaml runspec=verification
version: 2
source:
  kind: verification
  id: invalid-import-refused-preserving-state
operations:
  - call:
      surface: web
      module: dashboard
      verb: readInvalidImportPreservedState
    body:
      name: $COWORKER
      badKey: $INVALID_KEY
    assert:
      - expr: ".data.refused == true"
        check: the invalid import status names the failure and bad key
      - expr: ".data.preserved == true"
        check: the prior coworker's name, instructions, image, harness, and sandbox stay intact
      - expr: ".data.warningsStillShown == true"
        check: all three risk warnings stay visible
```
