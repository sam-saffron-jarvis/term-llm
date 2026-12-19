/**
 * Mirrors the server's display-label rule: one line, at most 76 characters,
 * no mentions. Labels are untrusted plain text, never Markdown or identity.
 */
export function displayLabel(value: unknown): string {
  if (typeof value !== 'string') return '';
  const text = value
    .replace(/\p{Cc}/gu, ' ')
    .replace(/\s+/g, ' ')
    .trim();
  return !text || [...text].length > 76 || text.includes('@') ? '' : text;
}
