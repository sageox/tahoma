Feature: Coworker Config tab and revisions
  Operators can configure watched channels and calling people in the Config words form,
  watch Edit raw JSON stay in sync, save revisions with automatic notes, restore earlier
  revisions, and see the words form safely disable itself when raw JSON is invalid or uses
  mixed-case keys.

  Background:
    Given Olivia is signed in to a fresh tahoma with the coworkers Finch, Wren and Robin

  Scenario: Olivia configures watched channels and calling people in words, saves, and restores
    Given the Slack channel "C0OPS" is named "#ops"
    When Olivia opens Finch's Config tab and adds watched channel "#ops" with calling people enabled
    Then Edit raw should show watched channel "C0OPS" and calling people enabled with the auto note
    When Olivia saves Finch's Config tab without a note
    Then Finch should be at revision 2 watching "#ops", calling people enabled, and the auto note for Tom
    When Olivia restores revision 1 on Finch's Config tab
    Then Finch should be at revision 3 watching no channels, calling people disabled, and "rollback to revision 1" for Tom

  Scenario Outline: Invalid or mixed-case JSON in Edit raw disables the words form
    When Olivia opens Finch's Config tab
    And Olivia enters <raw> in Edit raw
    Then the Config words form should be disabled with <explanation>

    Examples:
      | raw                 | explanation         |
      | {bad                | Not valid JSON yet: |
      | {"Watch":["C0OPS"]} | as "watch"          |
