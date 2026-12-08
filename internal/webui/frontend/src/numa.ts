import type { HostContainer, HostProcess, LogicalCPU, Topology } from './types'

export const busyCPUPercent = 50
export const warmCPUPercent = 15

export function selectedGPUNuma(topology: Topology | undefined, gpuUuids: string[]): Set<number> {
  const nodes = new Set<number>()
  for (const gpu of topology?.gpus ?? []) {
    if (gpuUuids.includes(gpu.uuid)) nodes.add(gpu.numaNode)
  }
  return nodes
}

export function cpuSelectable(cpu: LogicalCPU, numa: Set<number>): boolean {
  if (!cpu.allocatable) return false
  if (numa.size === 0) return true
  return numa.has(cpu.numaNode)
}

export function cpuPercentOf(byId: Record<string, number> | undefined, id: number): number {
  if (!byId) return 0
  return byId[id] ?? byId[String(id)] ?? 0
}

export function threadTone(allocatable: boolean, dockerFree: boolean, percent: number): 'unavailable' | 'free' | 'allocated' | 'hot' {
  if (!allocatable) return 'unavailable'
  if (percent >= busyCPUPercent) return 'hot'
  if (!dockerFree || percent >= warmCPUPercent) return 'allocated'
  return 'free'
}

function containerLive(state: string): boolean {
  return ['running', 'paused', 'created', 'restarting'].includes(state.toLowerCase())
}

export function containersOnCPU(containers: HostContainer[], cpuId: number): HostContainer[] {
  return containers.filter((item) => containerLive(item.state) && (item.cpuIds ?? []).includes(cpuId))
}

export function containersOnGPU(containers: HostContainer[], uuid: string): HostContainer[] {
  const seen = new Set<string>()
  return containers.filter((item) => {
    if (!containerLive(item.state) || seen.has(item.containerId)) return false
    const hit = (item.gpuUuids ?? []).includes(uuid) || (item.trainingGpuUuids ?? []).includes(uuid)
    if (!hit) return false
    seen.add(item.containerId)
    return true
  })
}

export function occupantText(containers: HostContainer[]): string {
  if (!containers.length) return '无人占用'
  return containers.map((item) => `占用人 ${item.ownerName || '外部'} · 容器 ${item.name}`).join('；')
}

export function processesOnCPU(processes: HostProcess[], cpuId: number): HostProcess[] {
  return processes.filter((item) => !item.cpuUnbounded && (item.cpuIds ?? []).includes(cpuId))
}

export function processesOnGPU(processes: HostProcess[], uuid: string): HostProcess[] {
  return processes.filter((item) => (item.gpus ?? []).some((gpu) => gpu.uuid === uuid))
}

export function processOccupantText(processes: HostProcess[]): string {
  if (!processes.length) return ''
  return processes.map((item) => `占用人 ${item.user || '未知'} · 主机进程 ${item.pid} ${item.command}`).join('；')
}

export function resourceNuma(topology: Topology | undefined, gpuUuids: string[], cpuIds: number[]): number[] {
  const nodes = selectedGPUNuma(topology, gpuUuids)
  for (const id of cpuIds) {
    const cpu = topology?.cpus.find((item) => item.id === id)
    if (cpu) nodes.add(cpu.numaNode)
  }
  return [...nodes].sort((a, b) => a - b)
}
