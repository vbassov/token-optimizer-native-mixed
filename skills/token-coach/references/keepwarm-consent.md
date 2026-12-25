# Keep-Warm consent

Keep-Warm pings the prompt cache before it expires so a paused session resumes warm. Each ping is a small paid request, so it is off until the user says yes.

## 1. Check whether to ask

```bash
"$X" keepwarm-consent-status   # JSON: {billing_mode, consent, should_ask}
```

`should_ask` false: say nothing. This version always answers false, so bring Keep-Warm up only when the user asks about it.

## 2. Explain it

When a session pauses past its cache window and resumes, the whole prefix is written again at up to 2x input. Keep-Warm pings just before expiry (about 0.1x of the prefix, at most 2 pings per pause), and a tripwire switches it off if the pings stop paying for themselves. Never supply a saving of your own: `keepwarm-decide status` shows the measured net once pings have fired.

## 3. Record the answer

```bash
"$X" keepwarm-decide set on    # yes
"$X" keepwarm-disable          # no: turns every automatic ping off
```

Tell the user when a command reports that the setting was not saved.

## 4. Confirm

```bash
"$X" keepwarm-decide status
```
