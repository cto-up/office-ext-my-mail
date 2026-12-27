# The page of My mail

What the page `inbox` (app `ctoup_mymail_app`) asks the service, and what it gets. Each call is `await app.run("ctoup_mymail_…", input)`: 64 KB of input, 256 KB of answer.

Three rules hold for every answer:

- What is under `quoted`, strangers wrote. Show it as text, but for `quoted.html`.
- A refused command rejects with `command_failed` and one sentence for the person, in their language. Show it; what they typed stays on the screen.
- Fields that are false, 0 or empty are left out.

## Open the page

1. Call `list` for the folder of the address (`inbox` when none). Show it.

   ```js
   await app.run("ctoup_mymail_list", { folder: "inbox" }); // inbox, drafts, sent, archive, trash
   ```

   ```json
   {
     "folder": "inbox",
     "unread": 3,
     "drafts": 1,
     "after": "7.151",
     "conversations": [
       {
         "id": "5f1c0c6bb0b6d0c1a2f3",
         "at": "2026-12-24T09:12:00Z",
         "unread": true,
         "files": true,
         "messages": [
           { "id": "i.7.201", "at": "2026-12-24T09:12:00Z", "unread": true },
           { "id": "i.7.198", "at": "2026-12-23T17:40:00Z", "answered": true }
         ],
         "quoted": { "people": [{ "name": "Léa Martin", "address": "lea@client.example" }], "subject": "Invoice 112 is wrong" }
       }
     ],
     "sendings": [{ "draft": "K7Q2…", "state": "waiting", "undoFor": 8200, "at": "2026-12-24T09:13:00Z" }]
   }
   ```

   - The newest first. `messages` too: the first is the last one received.
   - `people` are who wrote, or, in `drafts` and `sent`, who gets it; 5 at most.
   - In `drafts`, a line also has `draft`, `version` and, for an AI agent's, `preparedBy`: "Prepared by Vera".
   - `sendings` is there whatever the folder: see [Send](#send).

2. Ask the first words of the lines on the screen, 50 emails at most.

   ```js
   await app.run("ctoup_mymail_open", { messages: "i.7.201 i.7.190", words: true });
   ```

   ```json
   { "messages": [{ "id": "i.7.201", "quoted": { "words": "Hello Ben, the total of…" } }] }
   ```

3. Ask the first 10 emails ahead, without `read`, and keep them in memory.
4. For more, call `list` with `after`. Join a conversation whose `id` is already shown, and leave out a message `id` that is.
   No `after`: that was the end. "Read the list from the start": call it without `after`.
5. On `app.onRefresh`, call `list` again without moving what they read.

> Note: the number in the menu is the unread emails of the inbox. The service tells Office, at most 5 minutes late.

## Open an email

1. Call `open` with ids separated by spaces, 10 at most. Give `read: true` when the person opens it.

   ```js
   await app.run("ctoup_mymail_open", { messages: "i.7.201", conversation: true, read: true });
   ```

   ```json
   {
     "messages": [
       {
         "id": "i.7.201",
         "conversation": "5f1c0c6bb0b6d0c1a2f3",
         "ref": "0a94c1d2e3f405162738",
         "at": "2026-12-24T09:12:00Z",
         "unsubscribe": "one-click",
         "pictures": 2,
         "quoted": {
           "from": [{ "name": "Léa Martin", "address": "lea@client.example" }],
           "to": [{ "address": "ben@acme.com" }],
           "subject": "Invoice 112 is wrong",
           "text": "Hello Ben, …",
           "html": "<p>Hello <a data-link=\"0\">our site</a><img data-picture=\"0\" alt=\"Logo\" width=\"120\"></p>",
           "links": [{ "text": "our site", "address": "https://client.example/112" }],
           "files": [{ "file": "2", "name": "offer.pdf", "type": "application/pdf", "size": 48213 }],
           "answer": { "to": [{ "name": "Léa Martin", "address": "lea@client.example" }], "cc": [{ "address": "ana@acme.com" }] }
         }
       }
     ],
     "left": ["i.7.190"],
     "conversation": [{ "id": "s.3.41", "at": "2026-12-23T18:00:00Z" }, { "id": "i.7.201", "at": "2026-12-24T09:12:00Z" }]
   }
   ```

   | Field | Do |
   | --- | --- |
   | `left` | Did not fit: ask for them in another call |
   | `conversation` | Every email of the first one's conversation, sent ones too, the oldest first, 100 at most. Open those you miss |
   | `next` | The text goes on: call `open` again with that one `id` and `from: next`, and add its `text` |
   | `noHtml`, `shortened` | "This email is too large to show in full. Open it in your usual mail program." Show the `text` |
   | `unsubscribe` | Show **Unsubscribe** beside the sender |
   | `ref` | The same wherever the email is moved: keep it with a card made from it |

2. Show `html` when it is there, else `text`. It is already clean: it has no address, style, class or script. The only attributes are `data-link`, `data-picture`, `alt`, `width`, `height`, `colspan`, `rowspan`, `dir`.
3. On a link, call `app.openLink(links[n].address)`, `n` being its `data-link`.
4. On **Show pictures**, ask for them and set the `src` of the `<img>` whose `data-picture` is `picture`.

   ```js
   await app.run("ctoup_mymail_open", { messages: "i.7.201", pictures: "all" });
   ```

   ```json
   { "pictures": [{ "picture": 0, "data": "data:image/png;base64,…" }, { "picture": 1, "data": "" }], "next": 2 }
   ```

   `data` is empty for one that cannot be shown. `next`: call again with `picture: next`.

   > Note: `pictures: "inline"` gives only those inside the email, which tell its sender nothing. The others are fetched by the service, never by the browser, and their sender learns that the email was opened.

5. To save a file, call `file`, then `app.saveFile(answer.file)`.

   ```js
   await app.run("ctoup_mymail_file", { message: "i.7.201", file: "2" }); // { "file": "…", "size": 48213, "quoted": { "name": "offer.pdf" } }
   ```

A link to an email is the address `email/{id}` of the page, with an id such as `i.7.201~5f1c09aa`. What follows `~` is the mark of the mailbox: `open` refuses the link of another one. Give it to `open`, then use the `id` it answers.

```js
await app.run("ctoup_mymail_open", { messages: "i.7.201~5f1c09aa", conversation: true });
```

The id of an email changes when it is moved. "This email is no longer there": call `list` again.

## Search

```js
await app.run("ctoup_mymail_search", { text: "invoice 112", folder: "inbox" });
```

The answer is that of `list`. `text` is 200 characters at most.

## Write

The draft is in the person's own mailbox. The page keeps `draft` and `version`, and gives them back each time.

1. Save the first words as a new draft: for an answer, give `answers`, the id of the email.

   ```js
   await app.run("ctoup_mymail_save_draft", { answers: "i.7.201", text: "Hello Léa," });
   ```

   ```json
   { "draft": "K7Q2MZ4XW5T3N6P7R2S4V5Y6A7", "version": 1, "subject": "Re: Invoice 112 is wrong", "size": 812,
     "quoted": { "to": [{ "name": "Léa Martin", "address": "lea@client.example" }] } }
   ```

   Without `to`, an answer goes to `quoted.answer.to`. For all, give `cc` from `quoted.answer.cc`.

2. Save again with `draft`, the last `version`, and what changed. What is left out stays; `""` empties a field.

   ```js
   await app.run("ctoup_mymail_save_draft", { draft, version, to: "Léa <lea@client.example>, tom@client.example", text });
   ```

   - One save at a time: the next one needs the `version` of this one's answer.
   - Save 20 seconds after the last key, at the latest every minute while they type, and when they make the text small, leave or send. Office takes 300 changes an hour from a person on this page: on `rate_limited`, keep the text, call `app.setUnsaved(true)`, and save later.
   - "Changed elsewhere": the draft was saved in another window. Keep their text on the screen and offer to open the saved one.

3. Attach files with `app.pickFiles`, and take one out by its `file`. The answer is that of `save_draft`, with `quoted.files`.

   ```js
   const files = await app.pickFiles({ max: 10 });
   await app.run("ctoup_mymail_attach", { draft, version, files: files.map((f) => f.id) });
   await app.run("ctoup_mymail_attach", { draft, version, remove: "2" });
   ```

   Take `quoted.files` of each answer: the numbers change when a file goes.

4. Open a draft by its `draft` as well as by its id: `open { messages: draft }`. Its message has:

   ```json
   "draft": { "draft": "K7Q2…", "version": 3, "answers": "i.7.201", "preparedBy": "Vera", "quote": "On 2026-12-24 09:12 UTC, Léa Martin wrote:\n> Hello Ben, …" }
   ```

   `quote` leaves under the text, added by the service: show it folded, it cannot be changed. The text to edit is `quoted.text`.

   > Note: a draft of another mail program has an id in place of `draft`, and `version` 0. Save it once to get a `draft`; its formatting becomes plain text.

| Limit | |
| --- | --- |
| Text the person writes | 60,000 characters. The other bound is 64 KB of bytes for the whole input: about 30,000 characters of a text that is all accents, or 20,000 of Chinese. Check both before you call: `new Blob([JSON.stringify(input)]).size` |
| Subject | 500 characters |
| `to`, `cc`, `bcc` | 50 recipients in all, 10,000 characters each |
| Files | 20 for an email, 10 a call, about 18 MB in all: 25 MB as the email leaves |

## Send

1. Save, then call `send`.

   ```js
   await app.run("ctoup_mymail_send", { draft, version }); // { "draft": "…", "undoFor": 10000 }
   ```

2. Show "Sent · Undo" for `undoFor` milliseconds. On **Undo**, call `cancel_send`, then open the draft again.

   ```js
   await app.run("ctoup_mymail_cancel_send", { draft });
   ```

   The email leaves after that time, even if Office is closed. "Too late to undo": it is leaving.

3. Show each of the `sendings` of `list`. `app.onRefresh` runs when one changes.

   | `state` | Show | Offer |
   | --- | --- | --- |
   | `waiting` | "Sent", with **Undo** while `undoFor` is there. With a `reason`: "Not sent yet: we try again for 15 minutes" | **Undo** |
   | `handing` | "Sending…" | Nothing |
   | `sent` | "Sent" | Nothing. It goes from the list after an hour |
   | `failed` | "Not sent", with the reason below | **Open the draft**; **Try again**: `send { draft, version }`, with the `version` of its line in `drafts` |
   | `unsure` | "May have been sent. Look in Sent, or ask who should have it." | **Send again**: `send { draft, version, again: true }`; **It was sent**: `cancel_send { draft, sent: true }` |

   Hide from **Drafts** the lines whose `draft` is `waiting`, `handing` or `sent`.

   | `reason` | Say |
   | --- | --- |
   | `recipient` | The address number `recipient` was refused, counted from 1 through `to`, `cc`, then `bcc`. It left to nobody |
   | `login` | Your mailbox no longer lets you in: disconnect My mail, then connect it again, by signing in or with your password |
   | `certificate` | The server that sends did not prove who it is |
   | `too_large` | Your provider takes smaller emails: take a file out |
   | `refused` | Your provider refused this email |
   | `unreachable` | The server that sends did not answer for 15 minutes |
   | `changed` | The draft was changed after you selected Send: read it again |
   | `gone` | The draft is no longer in your mailbox |
   | `day` | You sent 200 emails today: send it tomorrow |

A draft that is `waiting`, `handing` or `unsure` cannot be saved, attached to or moved.

## Move, archive, delete, mark

```js
await app.run("ctoup_mymail_move", { messages: "i.7.201 i.7.198", to: "archive" }); // inbox, archive, trash, read, unread
```

```json
{ "undo": [{ "messages": "a.2.77 a.2.78", "to": "inbox" }] }
```

- **Undo**: call `move` again with each line of `undo`, as it is. An empty `undo` is a mail server that does not say where they went: do not offer it.
- 50 emails a call. Drafts and sent emails go to `trash` only. Nothing is deleted for good.

## Unsubscribe

1. Ask the person to confirm: the sender learns that the address is read.
2. Call it, then say "Asked to stop".

   ```js
   await app.run("ctoup_mymail_unsubscribe", { message: "i.7.201" });
   ```

## What an AI agent gets

`list`, `open`, `search`, `save_draft` and `move`, with 16 KB an answer, no `html`, `links` nor pictures, and 6,000 characters of a text at once. It cannot mark as read by opening, nor change a draft the person wrote. The service refuses it all the others.
