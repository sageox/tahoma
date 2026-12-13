---
aliases:
  primary:
    - "{persona} removes {coworker} by clicking Delete on its page and accepting the confirmation"
---

# Business action: Delete a coworker from its page

**Actor:** Olivia · **Goal:** delete the coworker from `/c/<coworker>` after confirming

## Steps
1. Open the coworker's page from the sidebar.
2. Arm the one-shot CDP `dialog` executor with `accept: true`.
3. Click **Delete**, confirm `POST /api/coworkers/<id>/delete`, and wait for the coworker to vanish from `#cwnav`.

```yaml runspec=primary
version: 2
source:
  kind: action
  id: delete-a-coworker
operations:
  - call:
      surface: web
      module: dashboard
      verb: deleteCoworkerFromPage
    body:
      coworker: $COWORKER
    assert:
      - expr: ".data.deleted == true"
        check: deleting removed the coworker from the sidebar
      - expr: ".data.confirmOpened == true"
        check: delete confirmation opened
      - expr: ".data.confirmType == \"confirm\""
        check: delete confirmation used browser confirm()
```
