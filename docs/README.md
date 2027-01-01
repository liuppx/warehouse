# Warehouse 文档

Warehouse 为个人、应用和服务保存文件及对象，通过 Web、WebDAV、S3 兼容接口、HTTP API 和资产 Tool 提供访问。本文档覆盖 Warehouse 的使用、实现、集成和运维。项目简介和本地启动命令见[项目 README](../README.md)。

## 按任务阅读

| 任务 | 推荐顺序 |
| --- | --- |
| 在网页管理、分享文件和目录，或配置客户端 | [用户指南](clients/用户指南.md) → [共享与授权](business/共享与授权.md) |
| 理解文件位置、权限和容量 | [核心概念](architecture/核心概念.md) → [系统架构](architecture/系统架构.md) → [数据结构](architecture/数据结构.md) |
| 接入 Warehouse 接口或文件协议 | [OpenAPI](openapi/README.md) → [WebDAV 请求链路](protocols/WebDAV请求链路.md)或 [S3 协议](protocols/S3协议.md) |
| 让 Knowledge、Skill 或模型客户端访问资产 | [Knowledge 数据接入](integrations/Knowledge数据接入.md)或[大模型接入规范](integrations/大模型接入规范.md) → [资产 Tool 契约](integrations/资产Tool契约.md) → [Tool 凭证与授权](identity/Tool凭证与授权方案.md) |
| 让社区应用从产品内发起 Warehouse 资产授权 | [社区应用授权 API 契约](integrations/应用授权API契约.md) |
| 从收到的共享资源创建公开分享链接 | [公开分享 API 契约](integrations/公开分享API契约.md) |
| 确认生产拓扑、安装、升级或排查故障 | [部署架构](architecture/部署架构.md) → [部署手册](operations/部署手册.md) → [运维手册](operations/运维手册.md) → [脚本说明](operations/scripts-specification.md) |
| 评估公网入口故障与高可用方案 | [VIP 切换示例](architecture/部署架构.md#虚拟-ip-如何切换) → [双入口高可用部署图](architecture/部署架构.md#目标入口高可用拓扑) → [隔离演练结果](architecture/部署架构.md#隔离演练结果) |
| 了解当前集群拓扑或评审后续能力 | [部署架构](architecture/部署架构.md#本地盘集群拓扑) → [本地盘集群方案](architecture/演进/本地盘集群方案.md) → [集群部署操作](operations/部署手册.md#本地盘集群部署) → [平台能力演进](architecture/演进/平台能力演进.md) |

## 目录与权威来源

| 目录 | 职责与关键文档 |
| --- | --- |
| `architecture/` | 项目术语以[核心概念](architecture/核心概念.md)为准。当前组件、数据流与边界见[系统架构](architecture/系统架构.md)，部署拓扑和故障范围见[部署架构](architecture/部署架构.md)。持久化模型以[数据结构](architecture/数据结构.md)和[数据库迁移](../internal/infrastructure/database/postgres.go)为准。集群路由、快照复制和接管见[系统架构的集群与多副本](architecture/系统架构.md#集群与多副本)。 |
| `architecture/演进/` | 集中维护[本地盘集群方案](architecture/演进/本地盘集群方案.md)、[平台能力演进](architecture/演进/平台能力演进.md)和[产品定位决策](architecture/演进/产品定位决策.md)。 |
| `business/` | 定义[资产空间](business/资产空间.md)、[共享与授权](business/共享与授权.md)、[存储配额](business/存储配额.md)、[加密目录](business/加密目录.md)和[通知邮件](business/通知邮件.md)的业务规则。资源共享的受众和操作权限在本目录维护。 |
| `identity/` | [身份认证](identity/身份认证.md)定义登录、令牌校验和访问身份。模型客户端的凭证范围、撤销等规则见 [Tool 凭证与授权](identity/Tool凭证与授权方案.md)。 |
| `integrations/` | 外部系统依照 [Knowledge 数据接入](integrations/Knowledge数据接入.md)、[大模型接入规范](integrations/大模型接入规范.md)、[资产 Tool 契约](integrations/资产Tool契约.md)、[社区应用授权 API 契约](integrations/应用授权API契约.md)和[公开分享 API 契约](integrations/公开分享API契约.md)完成对接。 |
| `openapi/` | 对外 JSON HTTP API 的请求、响应和错误字段以 [OpenAPI 定义](openapi/warehouse.openapi.yaml)为准。校验、生成和预览见[接口契约说明](openapi/README.md)。 |
| `operations/` | 运行参数以[配置模板](../config.yaml.template)为准。部署、升级和回滚见[部署手册](operations/部署手册.md)。巡检、接管、反向代理和排障见[运维手册](operations/运维手册.md)。 |
| `protocols/` | 维护 Warehouse 的 [WebDAV 请求链路](protocols/WebDAV请求链路.md)和 [S3 兼容行为](protocols/S3协议.md)。 |
| `clients/` | [用户指南](clients/用户指南.md)是网页操作和客户端配置的入口，也是 Web 界面内嵌帮助的来源。 |

## 阅读状态

| 状态 | 含义 |
| --- | --- |
| 当前实现 | 仓库已有的行为。涉及正式部署时，按对应版本的配置和验证结果判断。 |
| 已确认待实施 | 已经评审确认的方案，等待开发或上线。 |
| 实施中 | 已开始落地的方案。各文档标明已实现的能力及后续工作。 |
| 待评审 | 正在讨论的方案。 |
| 实验性 | 可在标明的环境验证，需要按文档确认适用范围。 |
| 历史或已废弃 | 用于追溯决策及兼容行为。现行做法以文档给出的入口为准。 |

## 维护文档

- 每个主题维护一处正文。新增专题时补上本页或子目录索引，涉及新角色、领域对象或协议术语时更新[核心概念](architecture/核心概念.md)。
- 新增、移动、重命名或删除文件时，一并检查仓库 README、相对链接和标题锚点、社区文档引用、前端内嵌帮助路径、Go embed 和 OpenAPI 构建命令。
- 接口或配置变更时，同步更新实际契约或模板及相关说明。运行步骤和示例使用占位符或测试数据，方案中待验证的内容标明适用状态。
- Git 仓库是编辑源。文档发布与 Project 文件柜同步遵循[社区项目文档规范](https://github.com/yeying-community/book/blob/main/yeying/specification/PROJECT_DOCS.md)。
