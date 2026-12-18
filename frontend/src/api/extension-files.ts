/** Shared wire encoding for owner source-file APIs (agents and skills). */
export type Content = string | Uint8Array;
export type FileInput = Content | { content: Content; executable?: boolean };
export type Revisions = Record<string, string | null>;

export interface FileRead<T = string> {
  content: T;
  revision: string;
  executable: boolean;
}

export interface SaveResult {
  name: string;
  revisions: Revisions;
}

export interface ReadOptions {
  encoding?: 'utf-8' | 'bytes';
}

export function encodeFile(input: FileInput) {
  const { content, executable } =
    typeof input === 'string' || input instanceof Uint8Array ? { content: input } : input;
  if (typeof content !== 'string' && !(content instanceof Uint8Array))
    throw new TypeError('Expected file content to be a string or Uint8Array');
  const bytes = typeof content === 'string' ? new TextEncoder().encode(content) : content;
  let binary = '';
  for (let offset = 0; offset < bytes.length; offset += 8192) {
    binary += String.fromCharCode(...bytes.subarray(offset, offset + 8192));
  }
  return { data: btoa(binary), executable };
}

/** Encodes every file; `null` (a deletion) passes through. */
export function encodeFiles(files: Record<string, FileInput | null>) {
  return Object.fromEntries(
    Object.entries(files).map(([path, input]) => [path, input === null ? null : encodeFile(input)]),
  );
}

/** Decodes a `{data, revision, executable}` read; text must be strict UTF-8. */
export function decodeRead(
  { data, revision, executable }: Omit<FileRead, 'content'> & { data: string },
  options?: ReadOptions,
): FileRead<Content> {
  const bytes = Uint8Array.from(atob(data), (char) => char.charCodeAt(0));
  const content =
    options?.encoding === 'bytes'
      ? bytes
      : new TextDecoder('utf-8', { fatal: true, ignoreBOM: true }).decode(bytes);
  return { content, revision, executable };
}
