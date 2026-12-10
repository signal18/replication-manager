// formatBytes: a byte count in binary units, "1.5 MB" (decimals, trailing zeros dropped), the one
// byte formatter of the GUI; "—" when unknown. No import: the node tests load it as is.
export const formatBytes = (bytes, decimals = 2) => {
  if (bytes == null || isNaN(bytes)) return '—'
  if (bytes === 0) return '0 Bytes'

  const k = 1024
  const sizes = ['Bytes', 'KB', 'MB', 'GB', 'TB', 'PB', 'EB', 'ZB', 'YB']
  const i = Math.max(0, Math.min(sizes.length - 1, Math.floor(Math.log(Math.abs(bytes)) / Math.log(k))))
  return `${parseFloat((bytes / Math.pow(k, i)).toFixed(decimals))} ${sizes[i]}`
}
