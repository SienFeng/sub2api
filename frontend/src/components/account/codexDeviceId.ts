const UUID_PATTERN = /^[0-9a-f]{8}(?:-[0-9a-f]{4}){3}-[0-9a-f]{12}$/i
const NIL_UUID = '00000000-0000-0000-0000-000000000000'

/**
 * 设备编号对应官方客户端的 installation_id，后端 normalizeOpenAIDeviceIDExtra 会再校验一次。
 * 留空表示自动生成；没有改动的旧值即使不是 UUID 也放行，否则历史账号无法保存其他设置。
 */
export function isCodexDeviceIdAccepted(value: string, saved = ''): boolean {
  const id = value.trim()
  return id === '' || id === saved || (UUID_PATTERN.test(id) && id !== NIL_UUID)
}
