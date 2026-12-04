import React from 'react'

export default function HistoryDetails({ record }) {
  return (
    <details>
      <summary>{record.target || '旧版快照'}</summary>
      <p>
        记录编号 <code>{record.id}</code>
      </p>
      {record.version && (
        <p>
          变更前版本 <code>{record.version}</code>
        </p>
      )}
      {record.rollback_id && (
        <p>
          撤销的记录 <code>{record.rollback_id}</code>
        </p>
      )}
      {record.changes?.length > 0 && (
        <ul>
          {record.changes.map((line, index) => (
            <li key={index}>{line}</li>
          ))}
        </ul>
      )}
      {record.scope !== 'change' && <p>此记录使用整段快照，恢复范围以预览为准。</p>}
    </details>
  )
}
