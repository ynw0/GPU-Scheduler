# GPU Scheduler

GPU Scheduler 是面向单台 Linux AI 训练服务器的 Docker 资源调度平台。它统一管理 Docker Image 与 Docker Compose 训练任务，按 CPU、GPU、内存和 NUMA 分配资源，并提供排队、配额、实时监控、审计和状态对账。

## 文档

- [设计目标](DESIGN_GOALS.md)
- [系统架构](ARCHITECTURE.md)
- [实施计划](IMPLEMENTATION_PLAN.md)
- [API 规范](api/openapi.yaml)
- [Linux 部署](DEPLOYMENT.md)
- [运维手册](OPERATIONS.md)
- [安全模型](SECURITY.md)
- [目标运行平台](TARGET_PLATFORM.md)

## 任务

- 新建任务可选 Image 或已登记的 Compose。GPU 可以自动分配整卡、手动点选整卡、自动订购一片 MIG，或手动点选一个 MIG 实例。CPU 可以按完整物理核分配，或指定线程。
- 容器名由系统生成，规则是「用户名-任务名」。任务名来自新建任务时填写的「任务名称」。Compose 容器会在这个名字后面再接服务名。
- 暂停冻住容器里的进程，显存继续占用，继续后原进程接着跑。停止会删除任务和容器。
- 调度器不保存显存里的训练进度，也不会替训练程序写 checkpoint。进程退出后，只有训练程序自己写到磁盘上的文件还在。
- 调度任务之间不互相抢占。排到的更高优先级任务需要显卡时，可以停掉占用该卡的外部容器。

## 界面

- 资源总览按 NUMA 显示 CPU 与 GPU。CPU 柱按该逻辑核的实际占用率从 0% 填到 100%，并标出百分比；颜色区分空闲、已分配和高负载。鼠标放在 CPU 柱、GPU 卡或 MIG 实例上，可看到占用人与容器名。
- 训练任务可查看容器日志。任务模板可复用配置。任务助手可在系统管理中配置，用于按资源和已有模板填写新建任务。
- 系统管理包含用户、团队、配额、Compose 来源、资源池、MIG 切分、审计、角色权限和助手。角色权限决定各项操作是否可用。

## 技术基线

- 固定 Ubuntu 20.04 裸机、Docker cgroup v1/cgroupfs
- Docker Engine 24.0.5（API 1.43）、Docker Compose 2.24.5
- NVIDIA Driver、NVIDIA Container Toolkit、NVML
- Go 1.26.7
- React 19.2、TypeScript、Vite 8.2、Node.js 24 LTS
- SQLite WAL

项目不提供 cgroup v2、Docker systemd cgroup driver、Windows 生产运行、GPU 时间片共享和多节点。

## 进程

- `gpu-scheduler-controller`：非特权 Web/API、调度、数据库、认证和通知。
- `gpu-scheduler-agent`：Linux 特权服务，访问 Docker、Compose、cgroup、系统拓扑和 NVML。
- Caddy：提供局域网 HTTPS。

Controller 与 Agent 只通过本机 Unix Socket 通信，Agent 不监听 TCP。
