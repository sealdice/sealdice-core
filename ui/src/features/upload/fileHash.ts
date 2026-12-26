type FileReaderCtor = typeof FileReader;

export async function blobToArrayBuffer(blob: Blob): Promise<ArrayBuffer> {
  if (typeof blob.arrayBuffer === 'function') {
    return await blob.arrayBuffer();
  }

  const FileReaderImpl = globalThis.FileReader as FileReaderCtor | undefined;
  if (!FileReaderImpl) {
    throw new Error('当前环境不支持读取文件内容');
  }

  return await new Promise<ArrayBuffer>((resolve, reject) => {
    const reader = new FileReaderImpl();
    reader.onerror = () => reject(reader.error ?? new Error('读取文件失败'));
    reader.onload = () => resolve(reader.result as ArrayBuffer);
    reader.readAsArrayBuffer(blob);
  });
}

export async function sha256Hex(buffer: ArrayBuffer): Promise<string> {
  const cryptoApi = globalThis.crypto?.subtle;
  if (cryptoApi) {
    const hash = await cryptoApi.digest('SHA-256', buffer);
    return bytesToHex(new Uint8Array(hash));
  }

  const { sha256 } = await import('js-sha256');
  return sha256(new Uint8Array(buffer));
}

const STREAM_HASH_THRESHOLD_BYTES = 32 * 1024 * 1024;
const STREAM_HASH_CHUNK_BYTES = 4 * 1024 * 1024;

export async function hashFile(file: Blob): Promise<string> {
  // 大文件（如固件升级包）按分片增量计算 SHA-256，避免一次性读入整包 ArrayBuffer 耗尽内存。
  if (file.size > STREAM_HASH_THRESHOLD_BYTES && typeof file.slice === 'function') {
    const { sha256 } = await import('js-sha256');
    const hasher = sha256.create();
    for (let offset = 0; offset < file.size; offset += STREAM_HASH_CHUNK_BYTES) {
      const end = Math.min(offset + STREAM_HASH_CHUNK_BYTES, file.size);
      const chunk = await blobToArrayBuffer(file.slice(offset, end));
      hasher.update(new Uint8Array(chunk));
    }
    return hasher.hex();
  }
  const buffer = await blobToArrayBuffer(file);
  return await sha256Hex(buffer);
}

function bytesToHex(bytes: Uint8Array): string {
  return Array.from(bytes)
    .map(byte => byte.toString(16).padStart(2, '0'))
    .join('');
}
