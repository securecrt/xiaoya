# muse-gadget-svc

Docker runtime for the Muse Gadget SDK service, one container
per user, plus the `speaker.say` command that announces
reminders on the Xiaoya speaker. Design and progress:
`docs/muse-gadget.md`.

Pairing is not done here: it needs Bluetooth and the Muse app,
so pair once on a host (desktop, `--run-as muse`), then copy
`identity.json`, `pairing.json`, `sdk_token` from
`/var/lib/musegadget` into `./state-<user>/` and start:

```sh
docker compose up -d --build            # Xin
docker compose --profile wei up -d      # + Wei
```

The SDK revision is pinned in the Dockerfile (`SDK_REF`) to the
revision reviewed in the design doc; bump it deliberately.
