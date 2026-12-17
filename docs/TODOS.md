# TODOS

## 20261216-1617 - done - 标量参数后者覆盖前者

- [x] 为 `lastWins*` 值类型和重复参数覆盖行为补充自动化单元测试

## 20261217-1443 - done - 默认配置自动加载与容器化

- [x] 为 `defaultConfPath()` 的查找顺序和 `--conf` 覆盖行为补充自动化单元测试

## 20261217-1531 - done - 监听地址与端口解析修复

- [x] 为 `resolveListenAddr` 补充单元测试，覆盖空地址、host:port、裸主机、IPv6、纯数字端口与 `--port` 覆盖
- [x] 修复 `assets/index.html` 中 `urlhash "js/index.js"` 找不到文件导致 `#no-such-file` 的问题（embed 根路径为 `assets/`）

## 20261217-1535 - done - 静态资源缓存刷新修复

- [x] 为 `urlhash` 补充回归测试，要求 `?t=` 为内容哈希（embed 文件 mtime 为零值，不能用 mtime）
- [ ] 用浏览器实测：修改 `index.js` 重新构建后，页面引用的哈希变化，且刷新后加载新版本
