Feature: Status cards and inline replies
  Coworkers keep a status card on work that needs a person or is moving.
  Operators see asks on Overview under "Needs a person", reply inline into
  Slack-linked threads, and watch cards update live to Done when cleared.

  Background:
    Given Olivia is signed in to a fresh tahoma with the coworkers Finch, Wren and Robin

  Scenario: Olivia replies inline to a Slack-linked ask card and sees it update live when cleared
    Given Finch has a waiting status card in Slack channel "#ops" needing "Olivia to approve the deploy"
    When Olivia replies "Approved, ship it" inline on the Overview ask card
    Then Finch should receive the answer "Approved, ship it" and post it to the Slack thread
    When Olivia opens the ask conversation and Finch clears its status card
    Then the open conversation card should update live to Done for Olivia
    And Tom should see the Done card and that Olivia answered on that conversation

  Scenario: Overview on a phone shows the "Needs a person" ask card with Reply
    Given Finch has a waiting status card on the web needing "Olivia to approve the deploy"
    When Olivia opens the dashboard on a phone
    Then Olivia should see the ask card needing "Olivia to approve the deploy" with a Reply button
