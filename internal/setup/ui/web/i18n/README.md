# Translating Backpocket Setup

Backpocket Setup is the desktop installer that puts Backpocket on a ZTE U60 Pro router. Its page speaks the 14
languages of Pocket Router: `en`, `ru`, `uk`, `de`, `pl`, `es`, `fr`, `it`, `pt-BR`, `nl`, `tr`, `ar` (right to
left), `zh-Hans`, `zh-Hant`. One file per language in this folder; `en.json` is the source.

The files other than `en` and `ru` start as copies of `en.json`. Translate the values, keep the keys.

## Rules

- **Keys stay exactly as in `en.json`.** The tests fail on a missing or extra key. Plural keys are the one exception
  (below).
- **Placeholders** in braces (`{n}`, `{fw}`, `{model}`, `{v}`, `{from}`, `{to}`, `{browser}`, `{time}`, `{code}`,
  `{url}`, `{setup}`, `{version}`) stay as they are, and every one in the English text must be there too; move them where your
  grammar needs them. The tests compare them with `en.json`. Values come in already formatted for your language
  (numbers, sizes, times), and the page keeps their direction in Arabic.
- **Plurals.** A key ending in `.one`, `.other` (and in other languages `.zero`, `.two`, `.few`, `.many`) is one
  message in several plural forms. Give the forms your language has in CLDR (for example Russian, Ukrainian and Polish:
  `one`, `few`, `many`, `other`; Arabic: `zero`, `one`, `two`, `few`, `many`, `other`; Chinese: `other` only). `other`
  is always required. Today only `password.wrong.*` is plural.
- **Names stay untranslated:** Backpocket, Backpocket Setup, Pocket Router, ZTE, U60 Pro, ADB, USB, Wi-Fi, macOS,
  Windows, Linux, Google, Chrome, Safari. Also file names and commands (`/etc/rc.local`, `/data/init.sh`,
  `android_winusb.inf`, `sudo apt install adb`), model codes (MU5250, MU5252) and firmware names (STD_PL B02).
- **Never the word "root"** (or "jailbreak"), in any language. Backpocket installs through the router's own USB
  debugging (ADB), turned on with the admin password. The one line about full system rights is `about.body`.
- **Tone:** plain and short, like a calm friend who knows routers. Short sentences, everyday words, no exclamation
  marks, no jargon the English doesn't use. Address the reader the way your language's system software does (for
  example "вы" in Russian, "Sie" in German, "vous" in French).
- **Quotes and arrows:** use your language's quotation marks. Menu paths use "→" between levels; in Arabic keep the
  arrow pointing the way Apple's Arabic help does.

## Apple's menu names (macOS)

`reach.mac.step1` names a real macOS menu path: **System Settings → Privacy & Security → Local Network**. Write it
with Apple's own names in your language, exactly as a Mac set to that language shows them (macOS 15 or later). Look
them up on a Mac or in Apple's support pages for your language (support.apple.com, switch the region). Don't
translate them yourself: a made-up name sends the user hunting. The Russian file has "Системные настройки →
Конфиденциальность и безопасность → Локальная сеть".

Windows names in `driver.step1` to `driver.step5` ("Device Manager", "Other devices", "Update driver", "Browse my
computer for drivers", "Let me pick from a list", "Have Disk…", "Android ADB Interface") work the same way: Microsoft's
names in your language, except "Android ADB Interface", which is the driver's own name and stays English.

## Where each text appears, and how long it may be

Lengths are rough limits in characters for Latin scripts; CJK can be about half. "Button" texts sit on one line in a
button about 480 px wide on desktop and 320 px on a phone.

| Keys | Where | Length |
|---|---|---|
| `lang.name` | the language's own name in the language menu | as is |
| `app.title` | the browser tab | keep "Backpocket Setup" |
| `app.beta_windows`, `app.dev` | a small pill next to the logo | 20 |
| `app.closed.*`, `app.reconnecting` | the tab when Setup has quit; a banner while it reconnects | title 40 |
| `footer.*`, `about.*` | the footer line and the About dialog | footer 60 |
| `btn.*` | buttons used on many screens | 22 |
| `*.title` (any screen) | the big heading of a screen | 40 |
| `searching.*`, `no_router.*`, `unsupported.*` | finding the router; `no_router.tip*` are bullet points | tips 90 |
| `home.*` | the start screen: router card, status line, the big button, "Other actions" rows (`home.repair` with its `.sub` line, and so on), a note on how Setup works | buttons 30, `.sub` 80 |
| `untested.*` | the firmware isn't B02; `untested.confirm` is a checkbox label | 70 |
| `password.*` | the admin password screen; `password.show`/`password.hide` sit inside the field | show/hide 8 |
| `signing_in.*`, `prepare.*`, `connecting.*`, `checking.*`, `collecting.*`, `removing.*`, `working.*` | progress screens with a spinner | |
| `cable.*` | "plug in a USB cable", a warning about charge-only cables, a note; `cable.continue` is the button | button 22 |
| `no_device.*` | the router didn't show up over USB: tips, the Linux udev note, the Windows driver button | buttons 30 |
| `driver_download.*`, `driver.*` | the one-time Windows driver step: five numbered steps and three buttons | buttons 26 |
| `no_usb_debug.*` | the firmware has no USB debugging: Setup can't install | |
| `step.*` | one line in a progress list ("Copying files") | 45 |
| `problems.*`, `problem.*` | what the router check found; one `problem.<code>` per line | 80 |
| `conflicts.*`, `conflict.*` | other add-ons found on the router; one `conflict.<code>` per line | 80 |
| `ready.*` | the plan before installing: a version badge, a checklist, the Automatic Updates checkbox (`ready.updates.label` bold, `.help` below), the button `ready.go.*` | go 16, label 60 |
| `wait.*` | under the progress list while the router restarts: `wait.elapsed` sits before a running "1:23" | elapsed 15 |
| `done.*` | after the install: `done.open` is the main button; `done.app_link` and `done.app` describe the iPhone app | open 22 |
| `reach.*` | on the Done screen when the browser can't reach the router: `reach.mac.*` for macOS (title, body, three numbered steps, a note on the macOS prompt), `reach.other.*` elsewhere, `reach.again` is the button | again 18 |
| `remove_confirm.*`, `removed.*` | removing Backpocket and the screen after it | buttons 22 |
| `diag_done.*` | diagnostics saved: a file path below the text, two buttons | buttons 34 |
| `failed.*`, `broken.*`, `err.*` | an error screen: the heading, then one `err.<code>` text explaining what happened and what to do | 220 |

## Checking your work

From the repository root: `go test ./internal/setup/ui/` checks keys, placeholders and plural forms. To see the page in
your language, run the demo against the fake router: `go run ./internal/setup/cmd/setup-demo -scenario fresh -browser`,
then pick the language in the menu at the top right (top left in Arabic). The fake admin password is `admin-pass`.
