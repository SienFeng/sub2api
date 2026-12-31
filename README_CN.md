# Sub2API

[English](README.md) | 中文 | [日本語](README_JA.md)

## 安装教程

### 方式一：Docker（推荐）

需要先装好 Docker 和 Docker Compose。数据库和 Redis 会自动装好。

```bash
mkdir -p sub2api-deploy && cd sub2api-deploy
curl -sSL https://raw.githubusercontent.com/SienFeng/sub2api/main/deploy/docker-deploy.sh | bash
docker compose up -d
```

打开 `http://服务器IP:8080` 登录。管理员邮箱和密码用下面的命令查看：

```bash
grep '^ADMIN_EMAIL=' .env
docker compose logs sub2api | grep "Generated admin"
```

### 方式二：Linux 脚本

需要先装好并运行 PostgreSQL 15+ 和 Redis 7+。支持 amd64 和 arm64。

```bash
curl -sSL https://raw.githubusercontent.com/SienFeng/sub2api/main/deploy/install.sh | sudo bash
```

安装完成后会自动启动。打开 `http://服务器IP:8080`，按页面提示填写数据库、Redis 和管理员账号。

## 更新

登录管理后台，点击左上角的版本号，有新版本时点击更新即可。Docker 部署也可以在 `sub2api-deploy` 目录执行：

```bash
docker compose pull && docker compose up -d
```

---

基于 [Wei-Shaw/sub2api](https://github.com/Wei-Shaw/sub2api) 修改，采用 [LGPL-3.0](LICENSE) 许可证。Copyright (c) 2026 Wesley Liddick
