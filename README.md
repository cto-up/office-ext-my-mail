# My mail

The service of the extension `com.ctoup.my-mail`. Each person connects their own mailbox (IMAP and SMTP), then reads, answers and sends their email in Office. Their emails and drafts stay in their mailbox: this service keeps none.

A real extension of Office to read and learn from, written in Go on the kit [`office-ext-go`](https://github.com/cto-up/office-ext-go).

> Note: it is under AGPLv3, and so is what you copy from it. To start an extension under your own license, copy the kit's
> [`examples/hello`](https://github.com/cto-up/office-ext-go/tree/main/examples/hello), under MIT.

The page is built from [PAGE.md](PAGE.md): every call, its answer, its errors and its limits.

## Run it

1. Make a database, and a role with a schema of its own:

   ```sql
   CREATE ROLE ctoup_mymail LOGIN PASSWORD '…' CONNECTION LIMIT 10;
   CREATE DATABASE extensions;
   \c extensions
   CREATE SCHEMA ctoup_mymail AUTHORIZATION ctoup_mymail;
   ALTER ROLE ctoup_mymail IN DATABASE extensions SET search_path = ctoup_mymail;
   ```

2. Start the service:

   ```bash
   OFFICE_URL='http://localhost:7001' OFFICE_EXT_DEV=1 PORT=7102 \
   DATABASE_URL='postgres://ctoup_mymail:…@127.0.0.1:5432/extensions' \
   ENCRYPTION_KEY="$(openssl rand -hex 32)" go run .
   ```

   Check: it stays up, and `ctoup_mymail_installations` exists in its schema.

   > Note: keep the key. Passwords written with a lost one cannot be read again.

3. In Office, install **My mail** under **Organization › Extensions**, open **My mail**, and connect a mailbox.
   Check: `ctoup_mymail_list` answers the inbox.

On a server: `docker network create extensions`, `docker build -t my-mail .`, then `IMAGE=my-mail PORT=7102 docker compose up -d`, with the variables below.
Check: `curl http://127.0.0.1:7102/healthz` answers the version of `extension.json`.

## Configure

| Variable | Is |
| --- | --- |
| `OFFICE_URL` | The Offices it answers, separated by commas: `https://acme.office.example` or `https://*.office.example` |
| `DATABASE_URL` | Its own role. It opens 4 connections |
| `ENCRYPTION_KEY` | 64 hexadecimal digits: encrypts the keys and each person's account, password and tokens included |
| `PUBLIC_URL` | Its own address, such as `https://ctoup-mymail.ext.office.example`: needed to sign in with a provider |
| `MICROSOFT_CLIENT_ID`, `MICROSOFT_CLIENT_SECRET` | The application registered at Microsoft. Empty: Microsoft is not offered |
| `MICROSOFT_TENANT` | One organization at Microsoft; `organizations`, for any, when empty |
| `GOOGLE_CLIENT_ID`, `GOOGLE_CLIENT_SECRET` | The same at Google |
| `PORT` | 8080 when empty |
| `GOMEMLIMIT` | `140MiB` in the image, for a container of 256 MB |

It calls out to mail servers (993 to read; 465, or 587 when 465 is closed, to send) and to port 443, for the servers of an address, pictures a person asked to see, and unsubscribing. Public addresses only.
To sign in, it calls `login.microsoftonline.com`, `accounts.google.com` and `oauth2.googleapis.com`.

To offer signing in, register an application at each provider, with `<PUBLIC_URL>/oauth/callback` as its return address:

| Provider | Where | Rights |
| --- | --- | --- |
| Microsoft | [Entra admin center](https://entra.microsoft.com), **App registrations**, platform **Web** | Delegated: `IMAP.AccessAsUser.All`, `SMTP.Send`, `offline_access`, `openid`, `email`, `profile` |
| Google | [Google Cloud console](https://console.cloud.google.com), **Google Auth platform**, a **Web application** | `https://mail.google.com/`, `openid`, `.../auth/userinfo.email` |

> Note: Google reviews an application that people outside your own organization use.

## Test

```bash
go test ./...                                              # what needs no database
OFFICE_EXT_TEST_DSN='postgres://role:…@127.0.0.1/db' go test -count=1 ./...
go test -race -skip TestMemory ./...                       # the race detector takes several times the memory
```

> Note: the tests drop every `ctoup_mymail_*` table of that role's schema. Give them a database to throw away.

## What it keeps

No word of an email, no name, no address, no text looked for: a test looks for them in every table and in all the logs.

| Table | Holds | Until |
| --- | --- | --- |
| `_installations`, `_deliveries`, `_migrations` | The kit's: key, secret, ids of Office's calls | The extension is removed |
| `_connections` | The kit's: each account as it was filled in, encrypted | The person disconnects |
| `_sign_ins` | The kit's: the tokens of who signed in, with their address, encrypted | 10 minutes when not finished, an hour when not saved, else until the person disconnects |
| `_mailboxes` | The names of the two servers, a keyed hash of whose it is | The person disconnects |
| `_sends` | The draft's random id, a keyed hash of the text approved, where its sending is, why it was not sent (a code) | An hour after it was sent; the draft is sent again or thrown away |
| `_sent_days` | How many emails left today (UTC) | The day after |

Logs hold installation ids and codes, never what a mail server answered.

## How an email leaves

The email is the draft in the person's own mailbox. It has a random id in a header of ours, `X-Office-Draft`, and the table has that id alone: an email that waits survives a restart, and nothing of it is here.

1. **Send** notes the draft's id and a hash of it, to leave 10 seconds later. Undo deletes the note.
2. The service reads the draft, checks the hash, and speaks to the mail server up to the last recipient. Undo still works.
3. It notes that the email may have left, and counts it. Undo is over.
4. It gives the email, without our headers nor hidden recipients, and notes the answer.
5. It puts a copy in Sent, deletes the draft, and marks the email it answers. It does this again until it works.

| It stops | Then |
| --- | --- |
| Before 3 | It starts again by itself within a minute: nothing left |
| The server answers 4xx, or not at all before it has the whole email | It tries again, for 15 minutes, then `failed` |
| The server answers 5xx, or refuses one recipient, the password or the certificate | `failed` with the reason, to nobody; the draft is as it was |
| In 4, before the server's answer | `unsure`: only the person sends it again, or says that it was sent |

> Note: a draft always leaves with the same `Message-ID`, so that a mailbox that gets it twice can tell.

> Note: Google and Microsoft put what is sent in Sent themselves: step 5 then only deletes the draft.

## Limits

| What | Limit | Over it |
| --- | --- | --- |
| An email, as it leaves | 25 MB, about 18 MB of files (`maxEmail`) | Refused, the draft is as it was |
| Text a person writes, subject | 60,000 and 500 characters (`maxText`, `maxSubject`); a page sends 64 KB in all | Refused, the draft is as it was |
| What is quoted of the email they answer | 60,000 characters (`maxQuote`) | Ends with `…` |
| Recipients, files of an email | 50 and 20 (`maxRecipients`, `maxFiles`) | Refused |
| Emails sent, unsubscribing by email included | 200 a day a person, in UTC (`maxSentADay`) | Refused, the draft is kept |
| A list, a search | 50 emails a call, 25 for an AI agent (`maxListed`) | `after` asks for the next |
| Text looked for | 200 characters (`maxSearch`), 25 seconds | Refused |
| Emails opened, first words, moved | 10, 50 and 50 a call (`maxOpened`, `maxWords`, `maxMoved`) | Refused |
| Text of an email in one answer | 60,000 characters, 6,000 for an AI agent (`textShown`) | `next` asks for the rest |
| What is read of one text or HTML | 1 MB as sent (`maxPart`) | `shortened` is true |
| HTML of one email | 180 KB once cleaned (`maxHTML`), 500 links, 50 pictures | `noHtml` is true, the text is there; the other links are plain text |
| One picture | 2 MB, 6 million points, 5 seconds (`maxPictureBytes`, `maxPixels`) | Not shown |
| Drafts looked through | The last 500 of the folder (`maxDrafts`) | An older one of ours is not found |
| IMAP connections | 3 a person, 60 in all, closed after 5 minutes (`maxOpenEach`, `maxOpen`) | The command waits, then says so |
| Contents in memory | 75 MB in all (`memory`) | The others wait |
| Emails leaving at once | 4 (`maxSends`) | The others wait |

## How it signs in at Microsoft and Google

- The kit runs the sign-in and keeps the tokens ([`office-ext-go`](https://github.com/cto-up/office-ext-go)). This service gives the scopes, and opens the mailbox with `XOAUTH2`.
- Who signs in has to be the address typed. The servers typed are then not used: a token goes to its provider's servers only, checked again at each connection.
- A token that a server refuses is renewed once, at once: an access taken back is known without waiting for the token to end.
- Without these applications, a Microsoft address is refused with a sentence that says why; the others use a password.

> Note: Microsoft takes work accounts here, not personal ones such as `outlook.com`.

## License

AGPLv3: see [LICENSE](LICENSE). Copyright (C) 2026 404Ville.
