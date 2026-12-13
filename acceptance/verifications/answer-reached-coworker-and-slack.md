---
aliases:
  verification:
    - "{coworker} should receive the answer {text} and post it to the Slack thread"
---

# Verification: Inline Overview answer reached the coworker and its Slack thread

## Observe
- `GET /api/conversations/<ASK_CONV>`: the human turn with the reply text succeeded and recorded the person as its author.
- Fake Slack `chat.postMessage` (`GET /slack/posts` on the SUT): a post was sent to the conversation's Slack channel and thread timestamp containing the answer text.

## Turns red when
- The inline reply box only posted in the UI or skipped queueing the coworker's turn.
- The reply did not cross-post to the conversation's Slack thread.
- The wrong persona or wrong Slack thread received the message.

```yaml runspec=verification
version: 2
source:
  kind: verification
  id: answer-reached-coworker-and-slack
operations:
  - call:
      surface: api
      module: tahoma
      verb: conversationAnswer
    body:
      persona: $PERSONA
      conversation: $ASK_CONV
      text: $TEXT
    assert:
      - expr: ".data.answered == true"
        check: the coworker received the reply turn and completed it
      - expr: ".data.turnState == \"succeeded\""
        check: the reply turn succeeded
      - expr: ".data.thread != \"\""
        check: the conversation has its Slack thread timestamp
    exports:
      SLACK_THREAD: ".data.thread"
  - call:
      surface: sut
      module: control
      verb: hasSlackPost
    body:
      channel: $ASK_CHANNEL_ID
      threadTs: $SLACK_THREAD
      contains: $TEXT
    assert:
      - expr: ".data.matched == true"
        check: fake Slack received the answer in the conversation's thread
```
