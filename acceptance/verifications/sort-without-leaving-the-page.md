---
aliases:
  verification:
    - "{persona} should be able to sort {coworker} into {group} without leaving {page}'s page"
---

# Verification: Olivia can sort the coworker without leaving its page

## Observe
- The page she opened in the Given is still the one open: same address, and no reload or
  navigation since (the document's load time is unchanged).
- Its Group field, hidden while there were no groups, is shown and offers the new group.
- Choosing it there puts the coworker in the group for Tom (`GET /api/overview` through Tom's
  origin, as in `coworker-is-in-group-for-tom.md`).

## Turns red when
- The Group field only appears after Olivia leaves and comes back to the page.
- Creating the group reloads the page or navigates away from it.

```yaml runspec=verification
version: 2
source:
  kind: verification
  id: sort-without-leaving-the-page
operations:
  - call:
      surface: web
      module: dashboard
      verb: sortOnOpenPage
    body:
      persona: $PERSONA
      coworker: $PAGE
      group: $GROUP
    assert:
      - expr: ".data.samePage == true"
        check: Olivia is still on the coworker's page, never left or reloaded
      - expr: ".data.offered == true"
        check: the page's Group field shows and offers the new group
      - expr: ".data.chosen == true"
        check: Olivia picked the group there
  - call:
      surface: api
      module: tahoma
      verb: groupOf
    body:
      persona: tom
      coworkers: $COWORKER
      group: $GROUP
    assert:
      - expr: ".data.match == true"
        check: tahoma has the coworker in the group, as Tom reads it
```
