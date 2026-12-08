import { useEffect, useRef, useState } from 'react'
import { useQuery } from '@tanstack/react-query'
import { api } from './api'
import { gpuDeviceLabel, gpuRequestLabel } from './gpuLabel'
import { hostMemoryBytes, realMemoryLimit, type Job, type JobAction, type JobSpec, type ResourceRequest, type Topology } from './types'

function statusLabel(status: string): string {
  const labels: Record<string, string> = {
    RUNNING: '运行中', PAUSED: '已暂停', QUEUED: '排队中', RESERVED: '已预约', FAILED: '失败',
    SUCCEEDED: '已完成', CREATING: '创建中', STARTING: '启动中', STOPPING: '停止中',
    CANCELED: '已取消', DRIFTED: '漂移', ORPHANED: '孤儿', DEGRADED: '降级',
  }
  return labels[status] ?? status
}

function formatBytes(value = 0): string {
  if (!value) return '0 B'
  if (value >= 1024 ** 3) return `${(value / 1024 ** 3).toFixed(1)} GB`
  if (value >= 1024 ** 2) return `${(value / 1024 ** 2).toFixed(1)} MB`
  return `${(value / 1024).toFixed(1)} KB`
}

function nextCloneName(name: string): string {
  const match = /^(.*)-(\d+)$/.exec(name)
  if (!match) return `${name}-2`
  return `${match[1]}-${Number(match[2]) + 1}`
}

function specResources(spec: JobSpec): ResourceRequest {
  if (spec.workload.kind === 'compose') {
    return spec.workload.services.find((item) => item.class === 'training')?.resources ?? spec.resources
  }
  return spec.resources
}

function cpuLabel(resources: ResourceRequest): string {
  if (resources.cpuMode === 'manual-threads') return `${(resources.cpuIds ?? []).length} 线程`
  return `${resources.cpuCount} 物理核`
}

export function JobDetail({
  job,
  topology,
  canWrite,
  onClose,
  onAction,
  onClone,
}: {
  job: Job
  topology?: Topology
  canWrite: boolean
  onClose: () => void
  onAction: (name: JobAction) => void
  onClone: (spec: JobSpec) => void
}) {
  const [logError, setLogError] = useState('')
  const logRef = useRef<HTMLPreElement>(null)
  const metrics = useQuery({
    queryKey: ['job-metrics', job.id],
    queryFn: () => api.jobMetrics(job.id),
    refetchInterval: 5000,
  })
  const latest = metrics.data?.[0]

  useEffect(() => {
    setLogError('')
    const el = logRef.current
    if (el) el.textContent = ''
    let got = false
    const source = new EventSource(`/api/v1/jobs/${job.id}/logs/stream`, { withCredentials: true })
    source.onmessage = (event) => {
      const node = logRef.current
      if (!node) return
      got = true
      const stick = node.scrollHeight - node.scrollTop - node.clientHeight < 48
      node.textContent = node.textContent ? `${node.textContent}\n${event.data}` : event.data
      if (node.textContent.length > 200_000) node.textContent = node.textContent.slice(-200_000)
      if (stick) node.scrollTop = node.scrollHeight
    }
    source.onerror = () => {
      if (!got) setLogError('日志流不可用')
      source.close()
    }
    return () => source.close()
  }, [job.id])

  const cpuValues = Object.values(latest?.cpuPercentById ?? {})
  const cpuAvg = cpuValues.length ? cpuValues.reduce((sum, value) => sum + value, 0) / cpuValues.length : 0

  return (
    <div className="dialog-backdrop" onMouseDown={(event) => { if (event.target === event.currentTarget) onClose() }}>
      <section className="job-dialog job-detail-dialog">
        <header className="dialog-header">
          <div><p className="eyebrow">JOB DETAIL</p><h2>{job.name}</h2></div>
          <button className="icon-button" onClick={onClose}>×</button>
        </header>
        <div className="dialog-body job-detail-body">
          <div className="form-column">
            <p>状态 {statusLabel(job.state)} · 优先级 {job.priority} · {job.spec?.purpose === 'inference' ? '推理' : '训练'}</p>
            {job.heartbeat && (
              <p>
                训练心跳 {job.heartbeat.phase}
                {job.heartbeat.epoch != null ? ` · epoch ${job.heartbeat.epoch}` : ''}
                {job.heartbeat.step != null ? ` · step ${job.heartbeat.step}` : ''}
                {` · ${job.heartbeat.ageSeconds}s 前`}
              </p>
            )}
            {job.runtime && (
              <p>
                运行探测 {job.runtime.dockerHealth || 'none'}
                {job.runtime.cpuActivity ? ' · CPU 活动' : ' · CPU 静'}
                {job.runtime.gpuActivity ? ' · GPU 活动' : ' · GPU 静'}
                {job.runtime.oomUnder ? ' · OOM' : ''}
              </p>
            )}
            {job.lastError && ['FAILED', 'CANCELED', 'ORPHANED'].includes(job.state) && (
              <div className="plan-conflict">{job.lastError}</div>
            )}
            {(job.allocations ?? []).map((item) => (
              <div className="plan-line" key={item.id}><span>{item.resourceType}</span><strong>{item.resourceType === 'gpu' ? gpuDeviceLabel(topology, item.resourceId) : item.resourceId}</strong></div>
            ))}
            {Object.entries(job.attempt?.containerIds ?? {}).map(([service, id]) => (
              <div className="plan-line" key={service}><span>容器 {service}</span><strong>{id}</strong></div>
            ))}
            {job.spec && <JobSpecView spec={job.spec} />}
            <div className="job-metric-grid">
              <div className="plan-line"><span>CPU</span><strong>{cpuValues.length ? `${cpuAvg.toFixed(1)}%` : '—'}</strong></div>
              <div className="plan-line"><span>内存</span><strong>{latest ? `${formatBytes(latest.memoryUsedBytes)} / ${formatBytes(realMemoryLimit(latest.memoryLimitBytes, hostMemoryBytes(topology)))}` : '—'}</strong></div>
              <div className="plan-line"><span>块设备读取</span><strong>{latest ? formatBytes(latest.blockIoReadBytes) : '—'}</strong></div>
              <div className="plan-line"><span>块设备写入</span><strong>{latest ? formatBytes(latest.blockIoWriteBytes) : '—'}</strong></div>
              {latest?.oomUnder && <div className="plan-conflict">容器当前处于 OOM 状态</div>}
              {latest && latest.memoryFailCount > 0 && <div className="plan-conflict">内存分配失败计数 {latest.memoryFailCount}</div>}
              {(latest?.gpus ?? []).map((gpu) => (
                <div className="plan-line" key={gpu.uuid}>
                  <span>GPU</span>
                  <strong>{gpu.utilizationPercent}% · {(gpu.memoryUsedBytes / 1024 ** 3).toFixed(1)} GB</strong>
                </div>
              ))}
            </div>
            {canWrite && (
              <div className="dialog-actions">
                {job.spec && <button className="secondary-action" onClick={() => onClone({ ...job.spec!, name: nextCloneName(job.spec!.name || job.name) })}>再开一次</button>}
                {job.state === 'QUEUED' && <button className="secondary-action" onClick={() => onAction('start')}>立即调度</button>}
                {(job.state === 'RUNNING' || job.state === 'DEGRADED' || job.state === 'DRIFTED') && <button className="secondary-action" onClick={() => onAction('pause')}>暂停</button>}
                {job.state === 'PAUSED' && <button className="secondary-action" onClick={() => onAction('resume')}>继续</button>}
                <button className="secondary-action" onClick={() => onAction('stop')}>停止</button>
                {(job.state === 'FAILED' || job.state === 'CANCELED' || job.state === 'ORPHANED') && <button className="primary-action" onClick={() => onAction('retry')}>重试</button>}
              </div>
            )}
          </div>
          <aside className="job-log-column">
            <div className="job-log-head">
              <p className="eyebrow">RUNTIME LOG</p>
              <h3>容器日志</h3>
            </div>
            {logError && <div className="plan-conflict">{logError}</div>}
            <pre ref={logRef} className="job-log" />
          </aside>
        </div>
      </section>
    </div>
  )
}

function JobSpecView({ spec }: { spec: JobSpec }) {
  const resources = specResources(spec)
  const workload = spec.workload
  return (
    <div className="job-spec">
      <p className="eyebrow">LAUNCH SPEC</p>
      <div className="plan-line"><span>类型</span><strong>{workload.kind === 'image' ? 'Image' : workload.kind === 'host' ? '主机进程' : 'Compose'}</strong></div>
      {workload.kind === 'host' && (
        <>
          <div className="plan-line"><span>命令</span><strong>{workload.command.join(' ')}</strong></div>
          <div className="plan-line"><span>工作目录</span><strong>{workload.workingDirectory}</strong></div>
          <div className="plan-line"><span>主机用户</span><strong>{workload.user}</strong></div>
        </>
      )}
      {spec.resourcePoolId && <div className="plan-line"><span>资源池</span><strong>{spec.resourcePoolId.slice(0, 8)}</strong></div>}
      {workload.kind === 'image' && (
        <>
          <div className="plan-line"><span>镜像</span><strong>{workload.image}</strong></div>
          {workload.command?.length ? <div className="plan-line"><span>命令</span><strong>{workload.command.join(' ')}</strong></div> : null}
          {workload.entrypoint?.length ? <div className="plan-line"><span>入口</span><strong>{workload.entrypoint.join(' ')}</strong></div> : null}
          {workload.workingDirectory ? <div className="plan-line"><span>工作目录</span><strong>{workload.workingDirectory}</strong></div> : null}
          {(workload.mounts ?? []).map((item, index) => (
            <div className="plan-line" key={`${item.source}-${index}`}>
              <span>挂载{item.readOnly ? '（只读）' : ''}</span>
              <strong>{item.source} → {item.target}</strong>
            </div>
          ))}
          {Object.entries(workload.environment ?? {}).map(([key, value]) => (
            <div className="plan-line" key={key}><span>环境</span><strong>{key}={value}</strong></div>
          ))}
          {(workload.publishedPorts ?? []).map((item, index) => (
            <div className="plan-line" key={`${item.hostPort}-${index}`}>
              <span>端口</span>
              <strong>{item.hostPort}→{item.containerPort}/{item.protocol || 'tcp'}</strong>
            </div>
          ))}
          {workload.shmSizeBytes ? <div className="plan-line"><span>共享内存</span><strong>{formatBytes(workload.shmSizeBytes)}</strong></div> : null}
          {workload.user ? <div className="plan-line"><span>用户</span><strong>{workload.user}</strong></div> : null}
          {workload.network ? <div className="plan-line"><span>网络</span><strong>{workload.network}</strong></div> : null}
        </>
      )}
      {workload.kind === 'compose' && (
        <>
          <div className="plan-line"><span>Compose 来源</span><strong>{workload.composeSourceId}</strong></div>
          {workload.services.map((item) => (
            <div className="plan-line" key={item.name}><span>服务</span><strong>{item.name} · {item.class}</strong></div>
          ))}
        </>
      )}
      <div className="plan-line"><span>GPU</span><strong>{gpuRequestLabel(resources)}</strong></div>
      <div className="plan-line"><span>CPU</span><strong>{cpuLabel(resources)}</strong></div>
      <div className="plan-line"><span>内存</span><strong>{formatBytes(resources.memoryBytes)}</strong></div>
      <div className="plan-line"><span>停止宽限</span><strong>{spec.stopGraceSeconds}s</strong></div>
    </div>
  )
}
