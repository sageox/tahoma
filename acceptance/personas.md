---
personas:
  - key: olivia
    name: Olivia
  - key: tom
    name: Tom
---

# Personas

Two synthetic people signed in to the same tahoma, each in a browser of their own: the
suite gives each persona its own session and its own origin, and the SUT
(`internal/tahoma/bdd_sut_test.go`) signs every request through that origin as that person,
the way the load balancer's Google sign-in does. Nothing is shared between them but tahoma.

Finch, Wren and Robin are coworkers, not personas: the SUT creates them on every reset.

# Olivia

The operator. She runs many coworkers, sorts them into groups and collapses the groups she
isn't watching. Every When is something Olivia does in the dashboard.

# Tom

Olivia's teammate. His fresh session is how a scenario checks what tahoma saved, rather
than what Olivia's page shows before tahoma saves it.
