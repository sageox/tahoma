Feature: Flagged turns and live running conversations
  Flagged turns appear on Overview and /runs/flagged, can be reviewed and undone with
  optimistic FlagHits conflict protection, and operators can cancel check-backs and
  running turns live on a conversation page.

  Background:
    Given Olivia is signed in to a fresh tahoma with the coworkers Finch, Wren and Robin

  Scenario: Olivia marks a flagged turn reviewed from Overview and then undoes the review
    Given Finch has a turn flagged with "AKIA…"
    When Olivia marks Finch's flagged turn reviewed from Overview
    Then the flagged turn count should be 0 on Overview for Tom
    When Olivia undoes the review on the Flagged turns page
    Then Finch's turn should be unreviewed again with 1 hit for Tom

  Scenario: Marking a stale flagged turn reviewed is refused with a 409 conflict warning
    Given Finch has a turn flagged with "AKIA…"
    And Olivia has the Flagged turns page open
    When Olivia's runs poll is held while a second hit "sk-ant-…" arrives and she clicks Mark reviewed
    Then Olivia should see a 409 conflict toast warning
    And Finch's turn should remain unreviewed with 2 hits for Tom

  Scenario: Olivia cancels a conversation's check-back and its running turn live
    Given Finch has a running turn saying "Checking logs" with a check-back in 10 minutes
    When Olivia opens that conversation and cancels the check-back
    Then the check-back should be gone and the turn running for Tom
    When Olivia cancels the running turn on that conversation
    Then the check-back should be gone and the turn cancelled for Tom
