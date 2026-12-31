# Moving a computer from peerlink to Crewbell

For the Claude agent that does the move, and the person who owns the computer. Follow the steps in order.

Written for Crewbell `39510c0` and phone app 0.68.0 (31 December 2026).

**Ask the owner first** wherever a step says **Owner**. Stop and ask if something doesn't match what's written here.

Three rules hold for the whole move:
- **Never run schedules in both.** Crewbell's stay off until peerlink has stopped.
- **Never open one chat in both.** Close it in peerlink before starting it in Crewbell.
- **Don't delete or edit `~/.peerlink`.** It's your way back. Keep it for at least 14 days.

**What has been tried.** On Windows, with a test copy and made-up data: a fresh download and build of this version, the import, moving an agent with its old chat, a message that waited for it, restarting Crewbell, turning schedules on and off, putting an agent to sleep, and the phone app with a real Claude agent. **Not tried, so go slowly and check each result:** switching off the peerlink plugin, stopping peerlink, PATH, start at login, Tailscale, pairing a second computer, `agy`, going back all the way, and everything on macOS and Linux. No schedule was left on long enough to run.

The commands are for a Bash shell (on Windows: Git Bash). They print no keys. Never print `~/.crewbell/hub.key`.

## 1. Check first (changes nothing)

**Who does the move:** a Claude session that is *not* a peerlink agent. While a session with the peerlink plugin is open, it can start peerlink again. So first run `claude plugin disable peerlink@peerlink` (**Owner**: OK?), then open a new Claude session and continue there. Sessions that are already open keep peerlink until they close.

```bash
curl -s http://127.0.0.1:7899/api/health       # peerlink's version
go version; git --version; node --version; claude --version; hc --version; tailscale version
ls ~/.peerlink
tailscale serve status                          # what is published now
```

| Needed | Why |
|---|---|
| Go, the version in `go.mod` or newer | builds Crewbell. A slightly older Go (1.21+) downloads the right one itself. |
| Node | runs the Claude plugin's hooks |
| `hc` (herdr) and `claude`, both on PATH | Crewbell starts agents in herdr terminals. Without `hc` it can't start any. |
| Tailscale | only for the phone |

Write down, for the owner:
- the agents and which are running (`~/.peerlink/agents.json`, `running.json`)
- the active schedules and when each runs next (`schedules.json`, `status` is `active`)
- open questions in peerlink's Inbox. **Owner:** answer these before the move.
- whether an old Companion server runs (`curl -s -o /dev/null -w '%{http_code}\n' http://127.0.0.1:8787/`). **Leave it running**, see step 8.

Pick a time with no schedule due in the next hour or two.

## 2. Back up

```bash
B=~/move-backup-$(date +%Y%m%d-%H%M); mkdir -p "$B"
cp -r ~/.peerlink "$B/peerlink"
cp ~/.claude/settings.json "$B/claude-settings.json"
tailscale serve status > "$B/tailscale-serve.txt"
[ -d ~/.gemini/config ] && cp -r ~/.gemini/config "$B/gemini-config"
[ -e ~/.crewbell ] && echo "STOP: Crewbell data already exists here. Ask the owner."
```

The backup holds keys and messages. Don't share it or put it in a git repo.

## 3. Build

Pick a folder that will stay where it is: start at login and the agents use this path.

```bash
git clone https://github.com/Gelmes/crewbell.git ~/crewbell && cd ~/crewbell
git checkout 39510c0            # the version this guide was tested with
EXE=bin/crewbell; [ "$OS" = Windows_NT ] && EXE=bin/crewbell.exe
go build -o $EXE ./cmd/crewbell && ./$EXE version
```

`version` must show `39510c0`. If antivirus flags the file, stop and tell the owner. Don't restore it or add an exception.

**Put `crewbell` on PATH.** The agents' tools start it by that name. Add `~/crewbell/bin` to the user's PATH, open a new terminal, and check that `crewbell version` works there.

## 4. Import (Crewbell is not running yet)

```bash
crewbell import --from ~/.peerlink --dry-run     # writes nothing
crewbell import --from ~/.peerlink
```

Compare the numbers with your list from step 1.

| Imported | How it arrives |
|---|---|
| Agents, with role, space and last chat | `held`: Crewbell won't start them until you release them |
| Two agents with the same name | the one seen last is kept, the older one is retired |
| Permission mode | always `ask`, also for agents that ran without asking before |
| Schedules | all off. Those with a gate, or that may start an agent, also need approval. |
| Rules, tasks, questions | copied. Rules that say "peerlink" need new wording. A rule that still waited for approval gets a card in the Inbox. |
| Default answers on open questions | shown, but never applied, even when their time has passed. The owner answers these. |

Import once, before moving any agent.

## 5. Start Crewbell

```bash
crewbell autostart install     # Owner: OK to start at login?
crewbell web                   # starts the hub and opens its page, signed in
curl -s http://127.0.0.1:7901/v1/health
```

- **Windows:** this adds `Crewbell.vbs` to the Startup folder. Nothing else to do.
- **macOS:** the file is written but not loaded: `launchctl load ~/Library/LaunchAgents/dev.crewbell.hub.plist`. Stop the hub first with `crewbell stop`. launchd has a short PATH, so check that agents still start.
- **Linux:** `systemctl --user enable crewbell`.

**Connect the agents.** Claude needs no install: Crewbell passes its plugin to each agent it starts. A `claude` you open by hand isn't connected; use `crewbell open <folder>`. For Antigravity (`agy`), see `plugins/agy/README.md`, and switch off peerlink's entry in `~/.gemini/config/mcp_config.json` and its folder in `~/.gemini/config/plugins`.

**To restart Crewbell later:** `crewbell restart`. It waits until the old one has fully stopped. If it reports an error, check `curl -s http://127.0.0.1:7901/v1/health`; if nothing answers, run `crewbell web`. In versions before `39510c0`, a restart could leave Crewbell stopped.

For the next steps:

```bash
cb() { curl -s -X "$1" -H "X-Crewbell-Key: $(cat ~/.crewbell/hub.key)" -H 'Content-Type: application/json' ${3:+-d "$3"} "http://127.0.0.1:7901$2"; echo; }
cb GET /v1/agents
cb GET /v1/schedules
```

## 6. Move the agents, one at a time

Start with one that matters least. For each agent:

1. Let it finish its turn, then close its peerlink session and its terminal. `hc ls` must not list a terminal with that agent's name any more.
2. Wait until its name is gone from `~/.peerlink/running.json` (about 3 minutes).
3. Release it, and **read the answer before you go on**:
   ```bash
   cb POST /v1/agents/a1/release '{}'
   ```
4. Only if that shows the agent and no `error`, start it. If messages were waiting, the release already started it, and the answer here is `already_online`. That's fine.
   ```bash
   cb POST /v1/agents/a1/start '{"force_fresh":false}'
   ```
5. Check that it knows its earlier work, and that a message to it gets an answer:
   ```bash
   cb POST /v1/messages '{"to_kind":"agent","to_ref":"a1","text":"What were we working on? Answer in one line."}'
   ```
   Only then move the next one.

   **Did messages wait for this agent while it was `held`?** It gets them when it starts, in its old chat. Check that it acted on them: an agent may read a waiting message and decide not to follow it. If so, tell it yourself in its terminal.

> **Close each agent in peerlink first.** Crewbell refuses to start an agent that peerlink still lists as running, whether by Start, a message, a schedule or an approval. Don't rely on that alone: a chat you opened by hand, outside peerlink, isn't in that list.

- **"still running in peerlink":** the session is still open or the 3 minutes aren't over. Don't use `force`.
- **"already uses name … but does not belong to":** an old terminal with that name is still open. Look at what runs in it, close it, then start the agent again.
- An agent you don't want to move can stay `held`.

## 7. Stop peerlink, then turn on the schedules

1. Close every session that still has the peerlink plugin.
2. Run `~/.peerlink/bin/peerlink stop`. **Owner:** click Stop in the window that appears.
3. Wait 2 minutes. `curl http://127.0.0.1:7899/api/health` must still fail. If it answers, a session started peerlink again: find and close it, then repeat.
4. Only now, for each schedule the owner wants to keep:
   - **It has no target agent:** set one first, or its message reaches nobody.
     `cb PATCH /v1/schedules/c2 '{"target_agent_id":"a1","target_name":"<agent name>"}'`
   - **It waits for approval. Owner:** read the prompt and the gate command, then OK.
     `cb POST /v1/schedules/c1/approve '{"enable":true}'`
   - **All others:** `cb PATCH /v1/schedules/c5 '{"enabled":true}'`
   - Should it wake a sleeping agent? Then `start_if_offline` must be `true`.

Repeating schedules don't catch up on runs from before you turned them on. **One-time schedules do:** if the time passed less than an hour ago, it runs as soon as you turn it on. So first check in step 1's list that peerlink hasn't already done it. If more than an hour has passed, it is marked as missed: do it by hand.

## 8. The phone

**Owner:** OK to publish Crewbell on your own Tailscale network? This makes it reachable for your own devices, not for the internet. Never use `tailscale funnel`.

```bash
tailscale serve status                                     # is 7902 free?
tailscale serve --bg --https=7902 http://127.0.0.1:7901
crewbell pair --host https://<this computer>.<your tailnet>.ts.net:7902
```

**Owner:** in the Companion app you use for your other Crewbell computer, open the side panel. The version at the bottom must be **0.68.0 or newer**. If it's older, close the app and open it again. Choose **Add a machine**, paste the Pair URL, and give this computer its own name. The code works for 10 minutes. Both computers now show in one app.

**Alerts:** both computers number their questions the same way (i1, i2, ...). Older versions could send an answer from an alert to the wrong computer; 0.66.1 and newer send it only to the computer the alert came from. When Crewbell on this computer asks to allow the phone's alert key, **Owner:** allow it. Then test it once with a harmless question from each computer.

**Answering permission questions:** imported agents ask before they run something. If one waits longer than about a minute, the phone gets an alert.
- **Claude:** its chat on the phone can show "Allow once" and "No". This is off until the **Owner** clicks **Allow phone answers** on the phone's card in Crewbell › Devices, on this computer.
- **Antigravity:** the phone shows the question, but you answer it on the computer.

**The whole chat on the phone:** off until the **Owner** allows it, on each computer separately. In Crewbell on this computer, open **Devices**, click **Allow full chat** on the phone's card, then OK. The button then says **Full chat: ON**. The phone can then read everything the owner and the agents write to each other. It works for Claude agents only, and private agents stay hidden.

**Keep the old Companion app for now** if you use any of these. For this computer, the new app can't yet do them:

| | Old app | New app |
|---|---|---|
| Chat | full, with every step | full once allowed (see above), with one line per step and no command output. Otherwise only Crewbell messages and the agent's current screen. |
| Sending pictures | yes | no |
| Live terminal | yes | no, only a view of the screen, behind the "Terminal" button |
| File changes | yes | no |
| Starting new agents | yes | no. A message does wake a sleeping agent. |
| Allow or Deny from the alert itself | yes | no, the alert opens the chat |

The old app's server and its Claude hooks are separate from peerlink, so they should keep working. Only its Peerlink tab goes offline.

## 9. Check afterwards

- Two agents can message each other and answer.
- A test question from an agent shows in Crewbell's Inbox, and the answer comes back.
- `curl http://127.0.0.1:7899/api/health` still fails.
- The next scheduled run happens **once**.
- Default answers: a **new** question that has a default and a waiting time (at least 24 hours) answers itself with that default when the time is up, and the agent is told so. Permission requests and other approvals never answer themselves.
- After the next login or restart, `http://127.0.0.1:7901/v1/health` answers. Agents don't reopen by themselves: they start on a message, a schedule or Start.

## 10. Going back to peerlink

1. **First** turn off every schedule in Crewbell: `cb PATCH /v1/schedules/c1 '{"enabled":false}'`, and so on.
2. Put each agent to sleep: `cb POST /v1/agents/a1/sleep '{"reason":"going back"}'`
3. `crewbell autostart uninstall`, then `crewbell stop`.
4. If you published it: `tailscale serve --https=7902 off`
5. `claude plugin enable peerlink@peerlink`, undo any `agy` change from the backup, and open a new Claude session. That starts peerlink.
6. Check peerlink's schedules at once: it may catch up on one-time runs that Crewbell already did. Cancel those.
7. Reopen each chat in its folder with `claude --resume <chat id>`.

Messages and answers made in Crewbell stay there; they don't copy back. Keep `~/.crewbell` too, in case you try again.
