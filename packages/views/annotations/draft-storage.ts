import { annotationDocumentSchema, type AnnotationDocument } from "@multica/core/annotations";

const pendingWrites = new Map<string, Promise<void>>();

function openDatabase(): Promise<IDBDatabase> {
  return new Promise((resolve, reject) => {
    const request = indexedDB.open("multica-annotation-drafts", 1);
    request.onupgradeneeded = () => request.result.createObjectStore("drafts");
    request.onsuccess = () => resolve(request.result);
    request.onerror = () => reject(request.error);
    request.onblocked = () => reject(new Error("Annotation storage blocked"));
  });
}

export async function readAnnotationDraft(key: string): Promise<AnnotationDocument | null> {
  await pendingWrites.get(key)?.catch(() => {});
  const db = await openDatabase();
  try {
    const value = await new Promise<unknown>((resolve, reject) => {
      const transaction = db.transaction("drafts", "readonly");
      const request = transaction.objectStore("drafts").get(key);
      transaction.oncomplete = () => resolve(request.result);
      transaction.onabort = () => reject(transaction.error);
      transaction.onerror = () => reject(transaction.error);
    });
    return value === undefined ? null : annotationDocumentSchema.parse(value);
  } finally { db.close(); }
}

export function writeAnnotationDraft(key: string, document: AnnotationDocument): Promise<void> {
  const previous = pendingWrites.get(key) ?? Promise.resolve();
  const next = previous.catch(() => {}).then(() => persistDraft(key, document));
  pendingWrites.set(key, next);
  return next.finally(() => {
    if (pendingWrites.get(key) === next) pendingWrites.delete(key);
  });
}

async function persistDraft(key: string, document: AnnotationDocument): Promise<void> {
  const db = await openDatabase();
  try {
    await new Promise<void>((resolve, reject) => {
      const transaction = db.transaction("drafts", "readwrite");
      transaction.objectStore("drafts").put(document, key);
      transaction.oncomplete = () => resolve();
      transaction.onabort = () => reject(transaction.error);
      transaction.onerror = () => reject(transaction.error);
    });
  } finally { db.close(); }
}
