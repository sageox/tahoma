---
aliases:
  verification:
    - "the New coworker dialog should show risk warnings for script harness, args, image, and setup.sh"
---

# Verification: New coworker dialog shows risk warnings for script harness, args, image, and setup.sh

## Observe
- Inside `dialog[open]` (with `docker` sandbox): `#n_setup_warn` names `setup.sh` and its script content, `#n_h_warn` names the `script harness` and `args`, and `#n_img_warn` warns about the imported container image.

## Turns red when
- Any of the three risk warnings (`#n_setup_warn`, `#n_h_warn`, `#n_img_warn`) stays hidden or drops the imported details.

```yaml runspec=verification
version: 2
source:
  kind: verification
  id: new-coworker-risk-warnings
operations:
  - call:
      surface: web
      module: dashboard
      verb: readNewCoworkerDialogWarnings
    assert:
      - expr: ".data.allShown == true"
        check: all three risk warnings for setup.sh, script harness with args, and image are shown
```
