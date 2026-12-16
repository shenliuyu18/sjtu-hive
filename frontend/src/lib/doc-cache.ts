// 预览资源（docx/xlsx/pptx/旧版 Office）按 URL 缓存响应字节。
// 同一文件反复打开或从列表切换回来时不必重新下载，内存只保留最近几份。
const MAX_ENTRIES = 6;
const cache = new Map<string, Promise<ArrayBuffer>>();

export function fetchDocumentBytes(url: string, signal?: AbortSignal): Promise<ArrayBuffer> {
  const hit = cache.get(url);
  if (hit) {
    // 命中缓存时把内容重新复制一份，避免调用方 transfer/写入时污染缓存。
    return hit.then((buffer) => buffer.slice(0));
  }
  const pending = fetch(url, { signal })
    .then((response) => {
      if (!response.ok) throw new Error(`HTTP ${response.status}`);
      return response.arrayBuffer();
    })
    .catch((cause) => {
      cache.delete(url);
      throw cause;
    });
  cache.set(url, pending);
  while (cache.size > MAX_ENTRIES) {
    const oldest = cache.keys().next().value;
    if (oldest === undefined) break;
    cache.delete(oldest);
  }
  return pending.then((buffer) => buffer.slice(0));
}
