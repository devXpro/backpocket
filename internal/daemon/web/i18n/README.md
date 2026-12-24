# Backpocket's page: strings for translators

Backpocket's page (the router's own web page at `http://192.168.0.1:9191`) shows every word from one JSON file per
language in this folder. `en.json` is the source. The other files start as copies of it: replace the English values
with your language and keep everything else as it is.

| File | Language | File | Language |
|---|---|---|---|
| `ru.json` | Russian (done) | `it.json` | Italian |
| `uk.json` | Ukrainian | `pt-BR.json` | Portuguese (Brazil) |
| `de.json` | German | `nl.json` | Dutch |
| `pl.json` | Polish | `tr.json` | Turkish |
| `es.json` | Spanish | `ar.json` | Arabic (the page turns right-to-left) |
| `fr.json` | French | `zh-Hans.json` | Chinese, Simplified |
|  |  | `zh-Hant.json` | Chinese, Traditional |

## Rules

- **Keys stay, values change.** Never rename, add or remove a key: `go test ./internal/daemon` checks that every file
  has exactly the keys of `en.json`. A key you leave in English shows in English; nothing breaks.
- **Placeholders stay.** `{profile}`, `{version}`, `{count}` and the like are filled in by the page. Keep each one,
  spelled as in English; move it wherever your grammar wants it. The tests check this too.
- **Plurals.** A value can be an object of plural forms instead of a string, picked by `{count}` through the
  browser's `Intl.PluralRules`: `zero`, `one`, `two`, `few`, `many`, `other` (`other` is required). Use the forms
  your language has, e.g. Russian `one`, `few`, `many`, `other`; Arabic all six; Chinese only `other`. Today only
  `signin.wrong` is plural.
- **Numbers, sizes, dates and times are not in the files.** The page formats them with the browser in your
  language: `3,5 GB`, `vor 2 Min.`, `24 дек.`. Only speed units are text: `rate.kbit`, `rate.mbit`, `rate.gbit`.
- **Keep these names untranslated:** Backpocket, Backpocket Setup, Pocket Router, WireGuard, VPN, Wi-Fi, MAC, IPv4,
  IPv6, DNS, GitHub, QR, JPEG, PNG, `.conf`, `[Peer]`, PrivateKey, PublicKey, Endpoint, `/etc/rc.local`.
  "Kill switch" may stay in English where your users know it so (the Russian file keeps it).
- **Tone:** plain, short and calm, like iOS Settings. Address the user the way iOS does in your language (Russian
  «вы», German «Sie»…). No exclamation marks, no jokes, no technical words beyond the names above.
- **Pocket Router's wording wins.** Where the iPhone app has the same term, use the app's translation, word for word.
  Its catalog is `PocketRouter/Resources/Localizable.xcstrings` in the Pocket Router app's repository
  (look up the English key, read your language). The shared terms:

  | Page key | App key | Page key | App key |
  |---|---|---|---|
  | `nav.devices` | Devices | `dev.speed`, `dev.limited` | Speed Limit |
  | `dev.today` | Today | `dev.down` | Download |
  | `dev.thismonth` | This Month | `dev.up` | Upload |
  | `dev.traffic` | Traffic | `dev.nolimit` | No Limit |
  | `dev.reset` | Reset Counter | `dev.since` | This Month counts from %@. |
  | `dev.sort` | Sort By | `dev.sort.name` | Name |
  | `dev.sort.usage` | devices.sort.usage | `dev.connected` | Connected |
  | `dev.offline` | Offline | `dev.paused*` | Speed limits are paused… (same sentences) |
  | `sys.check` | Check for Updates | `sys.model` | Model |
  | `sys.firmware` | Firmware | `signout` | Sign Out |
  | `ok`, `cancel`, `done`, `edit` | OK, Cancel, Done, Edit | | |

- **Never the word "root"** (nor its translation or transliteration, e.g. «рут») in a headline. Headline keys:
  every `nav.*` and `*.title` key, and `vpn.profiles`, `vpn.add`, `add.title`, `dev.traffic`, `dev.speed`,
  `dev.details`, `dev.connected`, `dev.offline`, `sys.version`, `sys.settings`, `sys.about`, `sys.page`,
  `sys.danger`, `sys.remove`, `sys.offer`, `sys.offer.beta`, `signin.button`, `removed.title`. The one sentence
  about "full system rights" (`sys.rmtext`) stays as plain as in English.

## Where each string shows

"Tight" marks a place with little room on a phone (390 pt wide); the number is the most characters that fit on one
line. The page wraps longer text onto a second line, so a longer word is not an error, but the shorter reads better.

### Everywhere

| Key | Where | Tight |
|---|---|---|
| `nav.vpn`, `nav.devices`, `nav.system` | the tab bar (phone), the sidebar and the large title of each section | 12 |
| `signout` | the Sign Out button (sidebar; System on a phone) | 16 |
| `loading` | a list before its first answer | |
| `edit`, `done` | the button over the profile list | 10 |
| `cancel`, `ok` | buttons of questions and of Add Profile | 12 |
| `close` | spoken label of the ✕ of a panel (screen readers) | |
| `language` | the language menu's label | |
| `never` | the last handshake when there was none | |
| `unreachable` | a banner when the router does not answer | |
| `failed` | a short message when a request fails | |

### Sign-in

| Key | Where | Tight |
|---|---|---|
| `signin.hint` | the line under the name on the sign-in card | |
| `signin.label` | the password field's label (also over Remove's password field) | |
| `signin.button`, `signin.working` | the button, and its text while it waits | 20 |
| `signin.wrong` | after a wrong password; `{count}` is how many tries are left before the router locks (plural) | |
| `signin.locked` | the router locked sign-in; `{time}` counts down, e.g. 4:52 | |
| `signin.failed` | the router could not check the password | |

### After Remove

| Key | Where |
|---|---|
| `removed.title` | the title of the screen after Backpocket is removed |
| `removed.text` | the line under it |
| `removed.hook` | an extra paragraph in a rare case (a start-up line stays) |

### VPN section

| Key | Where | Tight |
|---|---|---|
| `vpn.connected`, `vpn.connecting`, `vpn.off` | the big status word on the VPN card | 16 |
| `vpn.hint.connected` | under it when connected; `{profile}` is the profile's name | |
| `vpn.hint.connecting`, `vpn.hint.off` | under it in the other states | |
| `vpn.handshake`, `vpn.endpoint`, `vpn.rx`, `vpn.tx` | labels of the four tiles (half a phone width each) | 18 |
| `vpn.waiting`, `vpn.noprofile` | tile values while there is no handshake or no profile | 14 |
| `vpn.kill.state` | the kill switch line; `{state}` is `vpn.kill.on`, `vpn.kill.v4` or `vpn.kill.off` | |
| `vpn.kill.hint.on`, `vpn.kill.hint.v4`, `vpn.kill.hint.off` | the one-line meaning under it | |
| `vpn.profiles` | the header over the profile list | |
| `vpn.add` | the last row of the list, opens Add Profile | |
| `vpn.rename`, `vpn.delete` | small buttons on each profile in Edit mode | 12 |
| `vpn.empty`, `vpn.unreadable` | an empty list; a profile whose file can't be read | |
| `vpn.foot` | the note under the list | |
| `vpn.switch.title`, `vpn.switch.message`, `vpn.switch.ok` | the question before switching profiles while the VPN is on | button 14 |
| `vpn.rename.title`, `vpn.rename.ok` | the rename question with a text field | button 14 |
| `vpn.delete.title`, `vpn.delete.message` | the question before deleting a profile | |
| `vpn.first` | switching on with no profile | |

### Add Profile (a panel)

| Key | Where | Tight |
|---|---|---|
| `add.title` | the panel's title | |
| `add.name`, `add.nameph`, `add.home` | the name field, its grey example, the name offered for the first profile | |
| `add.paste`, `add.file`, `add.qr` | the three segments of a switch (a third of a phone width each) | 11 |
| `add.filehint`, `add.qrhint` | the line under the file pickers | |
| `add.address`, `add.full` | rows of the preview (with Endpoint and DNS) | |
| `add.yes`, `add.no`, `add.nodns` | preview values | |
| `add.preview`, `add.save`, `add.checking`, `add.reading`, `add.saving` | the main button and its waiting texts (half a phone width) | 16 |
| `add.pickqr`, `add.pickfile` | when no file is chosen | |

### Devices section and a device's panel

| Key | Where | Tight |
|---|---|---|
| `dev.sort`, `dev.sort.name`, `dev.sort.usage` | the sort switch (spoken label, two segments) | 10 |
| `dev.count` | over the list: `{online}` and `{total}` are numbers | |
| `dev.connected`, `dev.offline` | group headers; `dev.offline` also replaces the band of an offline device | |
| `dev.none`, `dev.off` | an empty list; device counting turned off | |
| `dev.month` | in each row: `{amount}` used this month, e.g. 12.1 GB | |
| `dev.guest` | in each row, a device on the guest Wi-Fi | |
| `dev.me` | a small badge on the device you are using | 14 |
| `dev.limited` | spoken label of the tortoise on limited devices | |
| `dev.foot` | the note under the list | |
| `dev.traffic`, `dev.today`, `dev.thismonth` | the panel's traffic group | |
| `dev.since` | under it: `{date}` with time | |
| `dev.reset`, `dev.reset.title`, `dev.reset.message` | the red row and its question; `{device}` is the name | button 14 |
| `dev.speed`, `dev.down`, `dev.up`, `dev.nolimit` | the speed limit group: two rows with a menu of speeds | |
| `dev.ownrule` | under it, only on the device you are using | |
| `dev.details`, `dev.mac` | the last group | |
| `dev.paused`, `dev.paused.*` | a note when the limits are paused, and why | |
| `band.2.4g`, `band.5g`, `band.6g` | the Wi-Fi band in each row | 8 |
| `rate.kbit`, `rate.mbit`, `rate.gbit` | speeds and limits: `{value}` is the number | 12 |

### System section

| Key | Where | Tight |
|---|---|---|
| `sys.version` | the first row's label (the product's name, usually untranslated) | |
| `sys.updates`, `sys.last` | row labels; their values are the next keys | 16 |
| `sys.uptodate`, `sys.notchecked`, `sys.checking`, `sys.available`, `sys.downloading`, `sys.installing`, `sys.failed`, `sys.rolledback`, `sys.needssetup`, `sys.restarting`, `sys.notback` | the Updates row's value | 30 |
| `sys.last.installed`, `sys.last.failed`, `sys.last.rolled_back`, `sys.last.stopped` | the Last update row's value; `{date}` is a short date | 30 |
| `sys.check` | the row that checks for updates | |
| `sys.offer`, `sys.offer.beta` | the update card's title | |
| `sys.install`, `sys.notes` | its button (`{size}`, e.g. 8.3 MB) and the release notes link | button 22 |
| `sys.failedmsg` | on the card after a failed try; `{reason}` comes from the router in English | |
| `sys.dltitle`, `sys.dl` | while downloading: the title and `{done} of {total}` under the bar | |
| `sys.installmsg` | while installing | |
| `sys.rbmsg` | after a roll-back: `{failed}` and `{current}` are versions | |
| `sys.nsmsg`, `sys.getsetup` | an update only Backpocket Setup installs; the button | button 26 |
| `sys.install.title`, `sys.install.message`, `sys.install.ok` | the question before installing | button 14 |
| `sys.settings`, `sys.channel`, `sys.stable`, `sys.beta` | the update settings group; Stable and Beta are a two-part switch | 12 |
| `sys.auto`, `sys.autohint` | the auto-install switch and the line under it | |
| `sys.about`, `sys.model`, `sys.firmware`, `sys.ruptime`, `sys.buptime`, `sys.hook`, `sys.source` | the About group's rows | 20 |
| `sys.hook.installed`, `sys.hook.absent` | the Autostart value | |
| `sys.page` | the phone-only group with the language menu and Sign Out | |
| `sys.danger`, `sys.rmtext`, `sys.remove`, `sys.rmpw` | the Remove card: header, text, red button, the message without a password | |
| `sys.rm.title`, `sys.rm.message`, `sys.rm.ok` | the second question before Remove | button 14 |
| `sys.wrongpw`, `sys.wait` | Remove's errors; `{time}` counts down | |

### Errors (`err.*`)

One message per error code of the router's API, shown in a short note at the bottom or under the form that caused it.
`err.limit_min` and `err.limit_own` have `{limit}` (a speed); `err.status` has `{status}` (an HTTP number).
