import { useState } from 'react'
import { api } from './api'
import type { JobSpec } from './types'

type Turn = { role: 'user' | 'assistant'; content: string }

export function AssistantDrawer({
  open,
  draft,
  onClose,
  onFill,
}: {
  open: boolean
  draft: () => JobSpec | undefined
  onClose: () => void
  onFill: (spec: JobSpec, templateName?: string) => Promise<void> | void
}) {
  const [turns, setTurns] = useState<Turn[]>([])
  const [text, setText] = useState('')
  const [pending, setPending] = useState(false)
  const [error, setError] = useState('')

  if (!open) return null

  const send = async () => {
    const content = text.trim()
    if (!content || pending) return
    const next = [...turns, { role: 'user' as const, content }]
    setTurns(next)
    setText('')
    setError('')
    setPending(true)
    try {
      const result = await api.assistantChat(next, draft())
      setTurns((current) => [...current, { role: 'assistant', content: result.message }])
      if (result.fill?.spec) await onFill(result.fill.spec, result.fill.templateName)
    } catch (err) {
      setError(err instanceof Error ? err.message : '助手请求失败')
    } finally {
      setPending(false)
    }
  }

  return (
    <aside className="assistant-drawer">
      <header>
        <p className="eyebrow">TASK ASSISTANT</p>
        <h3>任务助手</h3>
        <button className="icon-button" type="button" onClick={onClose}>×</button>
      </header>
      <div className="assistant-log">
        {!turns.length && <p className="field-hint">描述训练任务，或粘贴 docker run。助手会按当前空闲资源推荐配置，并写入新建任务。</p>}
        {turns.map((item, index) => (
          <div className={item.role === 'user' ? 'assistant-turn user' : 'assistant-turn'} key={index}>
            <strong>{item.role === 'user' ? '你' : '助手'}</strong>
            <span>{item.content}</span>
          </div>
        ))}
      </div>
      {error && <div className="plan-conflict">{error}</div>}
      <form onSubmit={(event) => { event.preventDefault(); void send() }}>
        <textarea
          value={text}
          rows={4}
          placeholder="例如：用 pytorch 镜像跑 python train.py，两张空闲卡，共享内存 16g"
          onChange={(event) => setText(event.target.value)}
        />
        <button className="primary-action" type="submit" disabled={pending || !text.trim()}>{pending ? '正在分析…' : '发送'}</button>
      </form>
    </aside>
  )
}
