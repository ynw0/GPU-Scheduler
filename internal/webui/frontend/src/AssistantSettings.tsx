import { useEffect, useState } from 'react'
import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query'
import { api } from './api'

export function AssistantSettings() {
  const queryClient = useQueryClient()
  const settings = useQuery({ queryKey: ['assistant-settings'], queryFn: api.assistantSettings })
  const [form, setForm] = useState({ baseUrl: '', apiKey: '', model: '' })
  useEffect(() => {
    if (settings.data) setForm(settings.data)
  }, [settings.data])
  const save = useMutation({
    mutationFn: () => api.saveAssistantSettings(form),
    onSuccess: (value) => {
      setForm(value)
      queryClient.setQueryData(['assistant-settings'], value)
    },
  })
  if (!settings.data && settings.isLoading) return <div className="empty-row compact"><span>正在读取助手配置…</span></div>
  return (
    <form className="admin-form assistant-settings" onSubmit={(event) => { event.preventDefault(); save.mutate() }}>
      <p className="field-hint">填写 OpenAI 兼容接口。三项都有值后，顶栏的任务助手才会回答。</p>
      <label>接口地址<input value={form.baseUrl} onChange={(event) => setForm({ ...form, baseUrl: event.target.value })} placeholder="https://example.com/v1" /></label>
      <label>密钥<input type="password" value={form.apiKey} onChange={(event) => setForm({ ...form, apiKey: event.target.value })} autoComplete="off" /></label>
      <label>模型<input value={form.model} onChange={(event) => setForm({ ...form, model: event.target.value })} placeholder="模型名" /></label>
      {save.error && <div className="plan-conflict">{String(save.error.message)}</div>}
      {settings.error && <div className="plan-conflict">{String(settings.error.message)}</div>}
      <button className="primary-action" type="submit" disabled={save.isPending}>{save.isPending ? '正在保存…' : '保存'}</button>
    </form>
  )
}
