import type { AnnotationImage } from "@multica/core/annotations";
import { createSafeId } from "@multica/core/utils";

export const MAX_IMAGE_BYTES = 20 * 1024 * 1024;
export const MAX_PROJECT_BYTES = 150 * 1024 * 1024;

export async function importAnnotationImage(file: File): Promise<AnnotationImage> {
  if (!["image/png", "image/jpeg", "image/webp"].includes(file.type) || file.size > MAX_IMAGE_BYTES || !file.size) {
    throw new Error("Unsupported image");
  }
  const source = await new Promise<string>((resolve, reject) => {
    const reader = new FileReader();
    reader.onload = () => typeof reader.result === "string" ? resolve(reader.result) : reject(new Error("Invalid image"));
    reader.onerror = () => reject(reader.error);
    reader.readAsDataURL(file);
  });
  const image = await new Promise<HTMLImageElement>((resolve, reject) => {
    const element = new Image();
    element.onload = () => resolve(element);
    element.onerror = () => reject(new Error("Invalid image"));
    element.src = source;
  });
  if (!image.naturalWidth || !image.naturalHeight || image.naturalWidth > 50000 || image.naturalHeight > 50000) throw new Error("Invalid image dimensions");
  return { id: createSafeId(), name: file.name, source, width: image.naturalWidth, height: image.naturalHeight, shapes: [] };
}
