// How an artifact version is shown, from its type and file name. Shared by
// the page (which viewer) and the main process (what may open in a browser).
import type { Artifact } from './shell';

export type ArtifactKind = 'image' | 'video' | 'html' | 'text' | 'file';

export function artifactKind(a: Pick<Artifact, 'mime' | 'filename'>): ArtifactKind {
  const m = a.mime.toLowerCase();
  const f = a.filename.toLowerCase();
  if (m.startsWith('image/') || /\.(png|jpe?g|gif|webp|svg|avif)$/.test(f)) return 'image';
  if (m.startsWith('video/') || /\.(mp4|webm|mov|m4v)$/.test(f)) return 'video';
  if (m === 'text/html' || /\.html?$/.test(f)) return 'html';
  if (m.startsWith('text/') || /json|xml|yaml|javascript|markdown/.test(m) || /\.(md|markdown|txt|json|ya?ml|csv|ts|js|css|py|go|sh)$/.test(f)) return 'text';
  return 'file';
}
