---
aliases:
  verification:
    - "the Config words form should be disabled with {explanation}"
---

# Verification: Config words form disables itself with an explanation

## Observe
- `#cfgfields` is disabled, `#cfgformbad` is visible explaining the form waits until `tahoma.json` JSON is valid, and `#cfgbad` includes `<explanation>`.

## Turns red when
- Invalid JSON or a mixed-case key in Edit raw leaves `#cfgfields` active or suppresses the explanation in `#cfgformbad` / `#cfgbad`.

```yaml runspec=verification
version: 2
source:
  kind: verification
  id: config-form-disabled
operations:
  - call:
      surface: web
      module: dashboard
      verb: readConfigFormInvalidState
    body:
      expectText: $EXPLANATION
    assert:
      - expr: ".data.disabledWithExplanation == true"
        check: Config words form is disabled and explains why
```
