---
aliases:
  primary:
    - "{persona} clicks Create and {decision} the confirmation"
---

# Business action: Submit New coworker confirmation

**Actor:** Olivia · **Goal:** handle the risk confirmation dialog when clicking **Create**

## Steps
1. Arm the one-shot CDP `dialog` executor for `accepts` or `cancels`.
2. Click `#n_go` (**Create**) and consume the captured `confirm()` dialog.

```yaml runspec=primary
version: 2
source:
  kind: action
  id: submit-new-coworker
operations:
  - call:
      surface: web
      module: dashboard
      verb: submitNewCoworker
    body:
      decision: $DECISION
    assert:
      - expr: ".data.confirmOpened == true"
        check: the Create confirmation dialog opened
      - expr: ".data.confirmType == \"confirm\""
        check: the confirmation used a browser confirm() dialog
      - expr: ".data.matches == true"
        check: accepting closed the dialog and cancelling left it open
```
