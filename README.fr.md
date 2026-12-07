# giga-simple-lists

Des listes à cocher, partagées en temps réel, à auto-héberger. Courses, choses à faire aujourd'hui,
projets de l'année : chaque liste n'est qu'une suite de cases à cocher, toujours modifiable. Un
binaire Go statique, un fichier SQLite, une image d'environ 16 Mo, moins de 30 Mo de RAM.

[English version](README.md)

![Une liste de courses rangée par catégories (fruits et légumes, frais, épicerie) : éléments à cocher, cochés en bas de leur catégorie, onglets des autres listes en haut](docs/screenshots/courses.png)

<p align="center">
  <img src="docs/screenshots/realtime.gif" width="620" alt="Deux téléphones sur la même liste de courses partagée : les éléments cochés ou ajoutés sur l'un apparaissent sur l'autre en moins d'une seconde">
</p>

## Fonctionnalités

- **Des cases à cocher**, avec un niveau de catégories (`# Fruits`), glisser-déposer, annulation.
- **Temps réel** : une case cochée sur un téléphone apparaît sur l'autre en moins d'une seconde.
- **Hors ligne** : l'appli s'ouvre sans réseau, les actions sont renvoyées au retour de la connexion.
- **Plusieurs comptes** : listes privées, partagées avec tous, ou avec des comptes choisis.
- **Lien public pour cocher seulement**, pour quelqu'un sans compte.
- **Tes données restent à toi** : export et import JSON, aucune connexion sortante.
- **Intégrations optionnelles** : jeton d'API (Home Assistant, raccourcis), proxy d'authentification.
- Appli web installable, modes clair et sombre, français ou anglais, amd64, arm64 et arm/v7.

Ni échéances, ni rappels, ni étiquettes, ni notes : l'appli ne fait qu'une chose, et une pull
request qui les ajoute sera refusée.

## Démarrage rapide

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
      LISTES_ORIGIN: https://listes.example.com   # URL publique exacte
      LISTES_LANG: fr
```

```sh
mkdir -p data && sudo chown 1000:1000 data
docker compose up -d
docker compose logs listes | grep invite   # lien pour créer le premier compte (admin)
```

À servir en HTTPS derrière un reverse proxy ; tous les autres sont invités depuis l'appli.

## Documentation

Le [guide](docs/GUIDE.fr.md) couvre tout le reste : déploiement durci, reverse proxy, réseau local
sans HTTPS, configuration, comptes, sauvegarde, intégrations, développement, architecture et
points de conception. Les choix de sécurité sont dans [SECURITY.fr.md](SECURITY.fr.md).

## Licence

MIT
