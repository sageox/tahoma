Feature: Organize coworkers into groups
  An operator running many coworkers sorts them into groups and collapses the ones they
  aren't watching, without losing sight of work in progress. Groups are shared by everyone
  signed in to the dashboard; whether a group is collapsed is each person's own.

  # Personas (acceptance/README.md): Olivia the operator and Tom her teammate are two
  # different people signed in to the same tahoma. Finch, Wren and Robin are coworkers.

  # Every scenario starts from a tahoma of its own. This also names Olivia first: Attest runs a
  # step that names nobody as the last person named, so a scenario's first step must name one.
  Background:
    Given Olivia is signed in to a fresh tahoma with the coworkers Finch, Wren and Robin

  Rule: A coworker sorted into a group is in that group for everyone

    Scenario: Olivia sorts a coworker into a group
      Given the group "Code" exists
      And Finch is in no group
      When Olivia sorts Finch into "Code"
      Then Finch should be in "Code" for Tom

    Scenario: Olivia takes a coworker out of its group
      Given Finch is in the group "Code"
      When Olivia takes Finch out of its group
      Then Finch should be in no group for Tom

    Scenario: Olivia changes her mind before the first move is saved
      Given the groups "Code" and "Ops" exist
      And Finch is in no group
      When Olivia sorts Finch into "Code" and, before that is saved, into "Ops"
      Then Finch should be in "Ops" for Tom

    Scenario: Olivia sorts a coworker on her phone, where nothing drags
      Given the group "Ops" exists
      And Olivia is using the dashboard on a phone
      When Olivia sorts Wren into "Ops"
      Then Wren should be in "Ops" for Tom

    Scenario: Olivia makes the first group while looking at a coworker
      Given there are no groups
      And Olivia is on Finch's page
      When Olivia creates the group "Ops"
      Then Olivia should be able to sort Finch into "Ops" without leaving Finch's page

  Rule: Collapsing a group quiets it without hiding live work

    Scenario: A collapsed group still shows the coworkers running inside it
      Given Finch and Wren are in the group "Code"
      And Finch has a turn running
      When Olivia collapses "Code"
      Then Olivia should see Finch under "Code", with as many turns running as tahoma reports for Finch
      And Olivia should not see Wren under "Code"

    Scenario: A collapsed group is Olivia's own
      Given the group "Code" exists
      When Olivia collapses "Code"
      Then "Code" should still be collapsed when Olivia comes back to the dashboard
      And "Code" should be open for Tom

  Rule: A group sorts coworkers and changes nothing about how they run

    Scenario: Deleting a group keeps its coworkers
      Given Finch and Wren are in the group "Code"
      When Olivia deletes "Code"
      Then Finch and Wren should be in no group for Tom
      And Finch and Wren should still answer, with their config unchanged

    Scenario: Sorting a coworker into a group does not change its config
      Given the group "Code" exists
      When Olivia sorts Robin into "Code"
      Then Robin's config should be at the same revision as before

  Rule: A group's name is unique, whatever its case

    Scenario Outline: Olivia is told a group name is not usable
      Given the group "Code" exists
      When Olivia creates a group named "<name>"
      Then Olivia should be told <reason>
      And the groups should still be just "Code"

      Examples:
        | name                                      | reason                                    |
        | code                                      | a group named "code" already exists       |
        |                                           | to name the group                         |
        | a name far longer than forty characters x | a group's name is at most 40 characters   |

  Rule: Every change to groups is accountable

    Scenario: The audit log records who sorted a coworker into which group
      Given the group "Code" exists
      When Olivia sorts Finch into "Code"
      Then the audit log should record that Olivia put Finch in "Code"
