---
aliases:
  verification:
    - "{persona} should see the ask card needing {needs} with a Reply button"
---

# Verification: Phone overview shows the "Needs a person" ask card with Reply

## Observe (at phone viewport 390×844)
- `#needs h2` reads `Needs a person`.
- The `#needs` ask row displays the requested needs text and a visible `Reply` button fitting within the viewport width.

## Turns red when
- Responsive CSS hides or clips the **Needs a person** ask card or pushes its **Reply** button past the 390px viewport.

```yaml runspec=verification
version: 2
source:
  kind: verification
  id: phone-ask-card-with-reply
operations:
  - call:
      surface: web
      module: dashboard
      verb: readAskCardOnPhone
    body:
      needs: $NEEDS
    assert:
      - expr: ".data.shown == true"
        check: Needs a person shows the waiting ask card
      - expr: ".data.visible == true"
        check: the ask card and Reply button are visible
      - expr: ".data.fitsViewport == true"
        check: the Reply button fits inside the phone viewport width
      - expr: ".data.hasReply == true"
        check: the card has a Reply button
```
