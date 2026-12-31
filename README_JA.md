# Sub2API

[English](README.md) | [中文](README_CN.md) | 日本語

## インストール

### 方法 1：Docker（推奨）

Docker と Docker Compose が必要です。データベースと Redis は自動で用意されます。

```bash
mkdir -p sub2api-deploy && cd sub2api-deploy
curl -sSL https://raw.githubusercontent.com/SienFeng/sub2api/main/deploy/docker-deploy.sh | bash
docker compose up -d
```

`http://サーバーIP:8080` を開いてログインします。管理者のメールアドレスとパスワードは次のコマンドで確認できます：

```bash
grep '^ADMIN_EMAIL=' .env
docker compose logs sub2api | grep "Generated admin"
```

### 方法 2：Linux スクリプト

PostgreSQL 15+ と Redis 7+ が起動している必要があります。amd64 と arm64 に対応しています。

```bash
curl -sSL https://raw.githubusercontent.com/SienFeng/sub2api/main/deploy/install.sh | sudo bash
```

インストール後、自動的に起動します。`http://サーバーIP:8080` を開き、画面の案内に従ってデータベース、Redis、管理者アカウントを設定してください。

## 更新

管理画面にログインして左上のバージョン番号をクリックし、新しいバージョンがあれば更新します。Docker の場合は `sub2api-deploy` ディレクトリで次のコマンドも使えます：

```bash
docker compose pull && docker compose up -d
```

---

[Wei-Shaw/sub2api](https://github.com/Wei-Shaw/sub2api) をもとに変更を加えたもので、[LGPL-3.0](LICENSE) ライセンスです。Copyright (c) 2026 Wesley Liddick
