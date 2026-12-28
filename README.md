# smtp-relay

Relay SMTP léger en Go. Il reçoit les mails de tes applications, les enregistre dans une file d'attente sur disque, puis les transmet à un serveur SMTP (Gmail, OVH, Mailjet…) avec des réessais.

- Un seul binaire statique dans une image `scratch`, sans root, pour amd64 et arm64.
- File d'attente persistante : aucun mail accepté n'est perdu en cas de panne ou de crash.
- Mêmes port et variables principales que [msmtpd-docker](https://github.com/loorisr/msmtpd-docker) et [OpenSMTPD-docker](https://github.com/loorisr/OpenSMTPD-docker).

## Démarrage

Adapte [`compose.yaml`](compose.yaml), mets le mot de passe dans `smtp_password.txt`, puis :

```bash
docker compose up -d
```

Tant que le paquet GitHub est privé, connecte d'abord Docker avec un jeton qui a le droit `read:packages` : `docker login ghcr.io`.

Tes applications envoient ensuite leurs mails sur le port 2500, sans TLS ni authentification.

`smtp_password.txt` doit être lisible par l'utilisateur 1000 du conteneur, par exemple avec `chown 1000 smtp_password.txt && chmod 400 smtp_password.txt`.

## Différence avec msmtpd

msmtpd transmet le mail pendant que l'application attend : un refus lui est renvoyé tout de suite. Ici, l'application reçoit `250 OK` dès que le mail est sur disque. Un refus du serveur distant apparaît donc plus tard, dans les logs, dans `queue list` et, si `BOUNCE_TO` est défini, par mail.

## Configuration

Une variable vide compte comme absente. Les réglages `on`/`off` acceptent aussi `true`/`false`.

### Serveur distant

| Variable | Défaut | Description |
|---|---|---|
| `SMTP_HOST` | **obligatoire** | Serveur auquel transmettre les mails |
| `SMTP_PORT` | `587`, ou `465` en TLS direct | Port du serveur |
| `SMTP_TLS` | `on` | Chiffre la connexion |
| `SMTP_STARTTLS` | `on` | `on` : STARTTLS (port 587 en général), `off` : TLS direct (port 465). Sans effet si `SMTP_TLS=off` |
| `SMTP_TLS_CHECKCERT` | `on` | Vérifie le certificat du serveur |
| `SMTP_AUTH` | `off` | `on` (choix automatique), `plain`, `login` ou `off` |
| `SMTP_USER`, `SMTP_USER_FILE` | | Identifiant, ou fichier qui le contient |
| `SMTP_PASSWORD`, `SMTP_PASSWORD_FILE` | | Mot de passe, ou fichier qui le contient |
| `SMTP_DOMAIN` | `localhost` | Nom annoncé par le relay |

Si STARTTLS est demandé mais que le serveur ne le propose pas, rien n'est envoyé. `SMTP_AUTH` exige `SMTP_TLS=on` : le mot de passe ne part jamais en clair.

Pour une autorité de certification privée, monte son certificat et indique son chemin dans `SSL_CERT_FILE`.

### Expéditeur et en-têtes

| Variable | Défaut | Description |
|---|---|---|
| `SMTP_FROM` | | Expéditeur utilisé si l'application n'en donne pas |
| `SMTP_ALLOW_FROM_OVERRIDE` | `on` | `off` : `SMTP_FROM` remplace toujours l'expéditeur de l'application |
| `SMTP_FROM_FULL_NAME` | | Nom affiché quand le relay ajoute un `From` |
| `SMTP_SET_FROM_HEADER` | `auto` | `auto` : ajoute `From` s'il manque, `on` : le remplace toujours, `off` : n'y touche pas |
| `SMTP_SET_DATE_HEADER` | `auto` | `auto` : ajoute `Date` s'il manque, `off` : n'y touche pas |
| `SMTP_REMOVE_BCC_HEADERS` | `on` | Retire l'en-tête `Bcc` |
| `SMTP_UNDISCLOSED_RECIPIENTS` | `off` | Remplace `To`, `Cc` et `Bcc` par `undisclosed-recipients:;` |
| `SMTP_DSN_NOTIFY` | `off` | Accusés demandés au serveur : `off`, `never`, ou une liste de `failure`, `delay`, `success` |
| `SMTP_DSN_RETURN` | `off` | Contenu renvoyé dans ces accusés : `off`, `headers` ou `full` |

Si le serveur n'accepte que ta propre adresse, utilise `SMTP_FROM=toi@example.com`, `SMTP_ALLOW_FROM_OVERRIDE=off` et `SMTP_SET_FROM_HEADER=on`.

### Relay

| Variable | Défaut | Description |
|---|---|---|
| `LISTEN_PORT` | `2500` | Port d'écoute |
| `ALLOWED_NETWORKS` | réseaux privés et locaux | Adresses ou réseaux CIDR autorisés, séparés par des virgules |
| `MAX_MESSAGE_SIZE` | `25M` | Taille maximale d'un mail |
| `QUEUE_MAX_AGE` | `72h` | Durée des réessais avant abandon |
| `QUEUE_WORKERS` | `2` | Nombre d'envois simultanés |
| `BOUNCE_TO` | | Adresse prévenue quand un mail est définitivement refusé |
| `DATA_DIR` | `/data` | Dossier de la file d'attente |
| `LOG_LEVEL` | `info` | `debug`, `info`, `warn` ou `error` |
| `TZ` | `UTC` | Fuseau horaire |

**Attention :** n'expose pas ce port sur Internet. Selon la configuration réseau de Docker, les connexions extérieures peuvent arriver avec l'adresse de la passerelle Docker, qui est privée : `ALLOWED_NETWORKS` ne les bloque alors pas.

### Venir de msmtpd-docker ou d'OpenSMTPD-docker

- `SMTP_TLS` vaut `on` par défaut, comme dans OpenSMTPD-docker. Il vaut `off` dans msmtpd-docker : ajoute `SMTP_TLS=off` si ton serveur n'a pas de TLS.
- Les variantes `_FILE` n'existent que pour `SMTP_USER` et `SMTP_PASSWORD`.
- `SMTP_FROM` ne remplace l'expéditeur de l'application que s'il est vide. Pour toujours le remplacer, comme dans OpenSMTPD-docker, ajoute `SMTP_ALLOW_FROM_OVERRIDE=off`.
- L'utilisateur du conteneur est 1000:1000. Change-le avec l'option `user:` de Docker : `PUID` et `PGID` sont ignorés.
- Pas d'authentification CRAM-MD5 ni SCRAM.
- Pas de motifs de substitution (`%U`, `%H`…) dans `SMTP_FROM`.

## File d'attente

| Situation | Effet |
|---|---|
| Serveur injoignable, erreur 4xx, mot de passe refusé | Réessai après 1 min, puis 2, 4… jusqu'à 1 h d'intervalle |
| Erreur 5xx | Échec définitif pour les destinataires concernés |
| Toujours en échec après `QUEUE_MAX_AGE` | Échec définitif |

Un mail en échec définitif est conservé 7 jours. Pendant ce temps, tu peux le renvoyer :

```bash
docker exec smtp-relay /smtp-relay queue list
docker exec smtp-relay /smtp-relay queue retry ID    # ou "all" pour tout renvoyer
docker exec smtp-relay /smtp-relay queue delete ID
```

- Si le relay est tué juste après un envoi, avant d'avoir noté le résultat, le mail peut partir en double.
- La file est dans `/data/queue.db`. Le fichier ne rétrécit pas, mais l'espace libéré est réutilisé.
- Avec un dossier de l'hôte à la place d'un volume, donne-le à l'utilisateur du conteneur : `chown 1000:1000 dossier`.

## Images

`ghcr.io/loorisr/smtp-relay` est reconstruite à chaque push sur `main` et chaque semaine. Elle n'est publiée que si les tests passent et si [Trivy](https://trivy.dev/) ne trouve aucune faille élevée ou critique déjà corrigée en amont.

| Tag | Contenu |
|---|---|
| `latest`, `main` | Dernière version de `main` |
| `X.Y.Z`, `X.Y` | Version publiée avec un tag git `vX.Y.Z` |
| `<commit>` | Version de ce commit |

## Développement

```bash
go test -race ./...
SMTP_HOST=localhost SMTP_PORT=1025 SMTP_TLS=off DATA_DIR=. go run .
```

Pour tester l'image :

```bash
docker build -t smtp-relay:test .
bash tests/smoke.sh smtp-relay:test
```
