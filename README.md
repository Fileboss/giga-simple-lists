# giga-simple-lists

Self-hosted checklists, shared in real time. Groceries, today's to-dos, this year's projects: every
list is just a series of checkboxes, always editable. One static Go binary, one SQLite file, a
~16 MB image, under 30 MB of RAM.

[Version française](README.fr.md)

![A grocery list grouped by category (fruit & veg, fresh, pantry): items to check, checked ones at the bottom of their category, tabs for the other lists at the top](docs/screenshots/groceries.png)

<p align="center">
  <img src="docs/screenshots/realtime.gif" width="620" alt="Two phones on the same shared grocery list: items checked or added on one appear on the other in under a second">
</p>

## Features

- **Lists of checkboxes**, with one level of categories (`# Fruit`), drag-and-drop, undo.
- **Real time**: a box checked on one phone shows on the other in under a second.
- **Works offline**: opens without network, changes are sent when the connection comes back.
- **Several accounts**: lists are private, shared with everyone, or with chosen accounts.
- **Check-only public link** for someone without an account.
- **Your data stays yours**: JSON export and import, no outgoing connection of any kind.
- **Optional integrations**: API token (Home Assistant, phone shortcuts), authentication proxy.
- Installable web app, light and dark mode, English or French, amd64, arm64 and arm/v7.

No due dates, reminders, tags or notes: the app does one thing, and pull requests adding those
will be declined.

## Quick start

```yaml
# compose.yaml
services:
  listes:
    image: ghcr.io/fileboss/giga-simple-lists:2
    restart: unless-stopped
    user: "1000:1000"
    read_only: true
    ports:
      - "127.0.0.1:5240:5240"
    volumes:
      - ./data:/data
    environment:
      LISTES_ORIGIN: https://lists.example.com   # exact public URL
      LISTES_LANG: en                            # or fr
```

```sh
mkdir -p data && sudo chown 1000:1000 data
docker compose up -d
docker compose logs listes | grep invite   # link to create the first (admin) account
```

Serve it over HTTPS behind a reverse proxy; everyone else is invited from the app.

## Documentation

The [guide](docs/GUIDE.md) covers everything else: a hardened deployment, reverse proxy, local
network without HTTPS, configuration, accounts, backup, integrations, development, architecture
and design notes. Security choices are in [SECURITY.md](SECURITY.md).

## License

MIT
