# 后端版本

版本直接取 Git 标签，提交号取当前 HEAD，不在源码中维护版本常量。

```sh
cd backend
make build
./bin/server --version
```

`make build` 自动调用 `git describe --tags --match 'v[0-9]*' --dirty`，把版本和提交号通过 Go `-ldflags` 编译进二进制。规则由 Git 提供：

- 干净的 `v0.3.0` 标签：版本为 `v0.3.0`。
- 标签后有提交：版本为 `v0.3.0-2-gabcdef0`。
- 存在已跟踪文件的未提交修改：追加 `-dirty`。
- 没有标签或 Git 信息：显示 `dev`。

管理页底部只显示 `v0.3.0` 或 `v0.3.0 · 开发版`，悬停查看完整版本和提交号。API `/admin/status.build`、启动日志和 `--version` 使用同一份信息。直接 `go build` 也能编译，未注入时显示 `dev (unknown)`。

CI 调用 `make version` 获取同样的版本信息，再通过 Docker 的 `VERSION`、`REVISION` 参数注入；无需单独的版本生成程序。master 推送和 `v*` 标签推送会触发构建，PR 只验证不推送。正式标签按语义化版本选择，开发构建不需要手动改版本。

手动构建有版本信息的镜像，在仓库根目录执行：

```sh
docker build -f backend/Dockerfile \
  --build-arg VERSION="$(git describe --tags --match 'v[0-9]*' --dirty)" \
  --build-arg REVISION="$(git rev-parse --short=12 HEAD)" \
  -t esp32-rss-display:local .
```

不传参数时，镜像中的版本默认为 `dev (unknown)`。
