# Memory between chats

Status: built for Local chats.

Memories are short facts about the user, such as "Prefers short answers.",
that new chats can use. Chat history itself is still never saved.

## How it works

- Off by default. The Memory page turns it on, and lists, adds, edits and
  deletes memories.
- Each memory is a Markdown file of up to 500 characters in the `memory` folder
  of the daemon's state directory. Other editors can change the files. A
  properties block at the top is ignored. Subfolders, hidden files and links
  are skipped.
- **Suggest memories** in a Local chat asks the model on this PC for facts in
  what the user wrote. The user saves or skips each one. The app drops lines
  that look like passwords, account details, email addresses or long numbers,
  because small models list them even when told not to.
- Shared mode chats never use memories, because donors could read them.

## Which memories go with a message

- If all memories fit in 1,500 characters, they all go.
- From a longer list, the first message gets the best fits up to 1,500
  characters. A later message can add those of its 12 best fits that the chat
  does not hold yet. A chat holds at most 3,000 characters.
- Fits are ranked by nomic-embed-text if it is downloaded, on this device and
  in its own process, so the chat model stays loaded. Without it, memories that
  share words with the message come first, then the newest.
- Memories are put in front of the user's message, not in a system message.
  Some chat templates have no system message, and the earlier part of the chat
  stays unchanged, so the model does not read it again.

## Measurements

With 25 memories and 18 questions that needed one or two of them (20 in all):

| Method | Found |
|---|---|
| nomic-embed-text, right memory in the top 5 | 17 of 20 |
| Shared words | 1 of 20 |

- Similarity scores do not separate related from unrelated memories: a cutoff
  of 0.5 kept 12 of 20 and still let through 4 memories a question. There is no
  cutoff.
- With 60 memories, "Is vegetarian." was not in the top 12 for a question about
  dinner. It was sent once the first message could fill 1,500 characters.
- With a mild instruction, Qwen3 8B brought up unrelated memories when asked
  only to say hi. With the current one it answers "Hi." and still uses the ones
  that matter.
- Qwen3 0.6B can still mix up a long list with itself.

## Not built

- A separate, off-by-default switch for Shared chats that shows what would be
  sent.
- Always sending chosen memories, for example an allergy.
- Asking questions about a folder of notes.
