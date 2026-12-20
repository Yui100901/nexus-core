# 单机 SQLite 部署与升级

升级后请单独备份与数据库配套的 [License HMAC 密钥](license-key-handling.md)。默认路径为工作目录下的 `data/license-hmac.key`。不要将数据库、密钥和旧版含明文的数据快照一起对外提供。

可写的本地文件库默认使用 WAL 日志、FULL 同步和单连接。服务启动时按连接串补齐未指定的选项，新建和替换连接都会应用。无需调整授权、席位或心跳间隔。单进程推荐沿用默认的内存席位，部署多个进程时另见[在线席位](seats.md)。

```yaml
db_list:
  default_db_name: test
  connect_list:
    - name: test
      db_type: sqlite
      db_path: ./data/nexus-core.db
      max_open_conns: 1
      max_idle_conns: 1
      conn_max_lifetime: 30
```

即使没有配置文件或省略连接数，两项连接数也默认为 1。已有配置中的显式值会保留。由旧版升级时，请把原先的 20 / 10 改成 1 / 1，或删除这两行。连接寿命的单位为分钟。内存库不自动启用 WAL，关闭最后一个连接会丢失内存数据。

## 写入与排队

- SQLite 同一时刻只允许一个写者。单连接将竞争移到 Go 连接池，读请求也需要等前一个操作完成。避免长事务和长时间占用查询结果。事务内的查询和写入必须使用传入的事务句柄，否则会等待自己手里的连接。
- 可写文件库默认采用 `_txlock=immediate`。注册等写事务先取得写锁，避免读后升级为写操作时立即遇到锁冲突。普通 SELECT 和显式只读事务不预占写锁。内存席位模式默认忙等待 5,000 毫秒，数据库席位模式默认 2,500 毫秒。此时限不包括 Go 连接池排队。
- 自定义参数仍可在路径后指定，例如 `?_pragma=busy_timeout(3000)&_txlock=immediate`。显式的 `_pragma=journal_mode(...)`、`_pragma=synchronous(...)`、`_txlock` 及连接数均优先。保留 FULL 同步以保证提交时的持久性。先在目标机器上复测心跳、集中注册、授权续期和后台列表，再决定是否调整连接数。
- 使用本地磁盘，确保目录可创建 `-wal` 和 `-shm` 文件。WAL 沿用 SQLite 自动检查点，长读事务可能延缓回写。监测剩余空间及 WAL 文件增长，排查时可在维护窗口通过 SQLite 客户端执行 `PRAGMA wal_checkpoint(PASSIVE);` 查看回写进度。不要手动删除正在使用的辅助文件。

## 升级与回退

1. 记录数据库实际路径及原配置。用 SQLite 在线备份接口生成一致快照，或完全停服后连同存在的 WAL、SHM、journal 文件一并备份。验证备份可读。在一台实例完成升级和迁移后再启动其他实例。
2. 核对原产品、授权和节点，检查注册、心跳、续费和管理查询。可用 `PRAGMA journal_mode;` 核实文件已切换为 WAL。同步级别和忙等待按连接生效，在另开的 SQLite 客户端读到的是该客户端自己的设置。
3. WAL 模式会持久保留在库文件中。如需退回 DELETE，先停掉所有访问该文件的进程，备份当前数据。用独占该库的 SQLite 客户端执行 `PRAGMA wal_checkpoint(TRUNCATE);`，确认成功后执行 `PRAGMA journal_mode=DELETE;` 并确认返回 `delete`。继续使用本版本时还需在 `db_path` 显式加入 `?_pragma=journal_mode(DELETE)`，已有查询参数则用 `&` 连接，避免下次启动重新启用 WAL。回退前验证目标版本的数据库兼容性，直接恢复旧快照会丢失备份后产生的业务数据。
