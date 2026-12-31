# Sub2API

English | [中文](README_CN.md) | [日本語](README_JA.md)

## Installation

### Option 1: Docker (recommended)

Requires Docker and Docker Compose. The database and Redis are set up for you.

```bash
mkdir -p sub2api-deploy && cd sub2api-deploy
curl -sSL https://raw.githubusercontent.com/SienFeng/sub2api/main/deploy/docker-deploy.sh | bash
docker compose up -d
```

Open `http://YOUR_SERVER_IP:8080` and log in. To see the admin email and password, run:

```bash
grep '^ADMIN_EMAIL=' .env
docker compose logs sub2api | grep "Generated admin"
```

### Option 2: Linux script

Requires PostgreSQL 15+ and Redis 7+, already running. Supports amd64 and arm64.

```bash
curl -sSL https://raw.githubusercontent.com/SienFeng/sub2api/main/deploy/install.sh | sudo bash
```

The service starts automatically. Open `http://YOUR_SERVER_IP:8080` and follow the prompts to set up the database, Redis, and admin account.

## Update

Log in to the admin dashboard, click the version number in the top-left corner, and update when a new version is available. With Docker, you can also run this in the `sub2api-deploy` directory:

```bash
docker compose pull && docker compose up -d
```

---

Modified from [Wei-Shaw/sub2api](https://github.com/Wei-Shaw/sub2api) and licensed under [LGPL-3.0](LICENSE). Copyright (c) 2026 Wesley Liddick
