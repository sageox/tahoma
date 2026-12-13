Feature: Creating and deleting coworkers
  Importing a folder warns clearly before running a coworker's script, args, image, or
  setup.sh, refuses malformed tahoma.json keys without losing prior form state, requires
  confirmation before creating, and deleting a coworker removes it for everyone and records
  the deletion in the audit log.

  Background:
    Given Olivia is signed in to a fresh tahoma with the coworkers Finch, Wren and Robin

  Scenario: Olivia imports a risky folder, rejects an invalid folder, cancels then accepts Create
    When Olivia opens the New coworker dialog and imports a risky folder for "Scout"
    Then the New coworker dialog should show risk warnings for script harness, args, image, and setup.sh
    When Olivia imports an invalid folder with an "argſ" key
    Then the invalid import should be refused and keep Scout's prior fields and warnings
    When Olivia clicks Create and cancels the confirmation
    Then Scout should not exist for Tom
    When Olivia clicks Create and accepts the confirmation
    Then Scout should exist with its imported config for Tom

  Scenario: Olivia deletes a coworker from its page
    When Olivia removes Wren by clicking Delete on its page and accepting the confirmation
    Then the coworker Wren should be gone for Tom
    And the audit log should record that Olivia deleted Wren
