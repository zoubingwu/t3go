import type { DraftId } from "~/composerDraftStore";
import type { ScopedThreadRef } from "@t3tools/contracts";
import type { RightPanelSurface } from "~/rightPanelStore";
import { Dialog, DialogPopup, DialogTitle } from "~/components/ui/dialog";
import { AttachmentFilePreview } from "./AttachmentFilePreview";

export function PreviewDialog({
  surface,
  threadRef,
  composerDraftTarget,
  draftRoot,
  onClose,
}: {
  surface: Extract<RightPanelSurface, { kind: "file" }>;
  threadRef: ScopedThreadRef;
  composerDraftTarget: ScopedThreadRef | DraftId;
  draftRoot: string | null;
  onClose: () => void;
}) {
  const { relativePath: path, attachment } = surface;
  const { environmentId, threadId } = threadRef;
  const name = attachment?.name ?? path.split(/[\\/]/).at(-1) ?? path;
  const resource = draftRoot
    ? { _tag: "draft-workspace-file" as const, cwd: draftRoot, path }
    : { _tag: "media-file" as const, threadId, path };
  return (
    <Dialog
      open
      onOpenChange={(open) => {
        if (!open) onClose();
      }}
    >
      <DialogPopup
        className="h-[82dvh] max-w-4xl overflow-hidden p-0 max-sm:h-[94dvh]"
        showCloseButton={false}
      >
        <DialogTitle className="sr-only">{name}</DialogTitle>
        <AttachmentFilePreview
          key={surface.id}
          name={name}
          sizeBytes={attachment?.sizeBytes ?? 0}
          mimeType={attachment?.mimeType ?? ""}
          asset={
            attachment
              ? { environmentId, attachmentId: attachment.id }
              : { environmentId, resource }
          }
          origin={attachment ? "Attachment" : "File"}
          threadRef={threadRef}
          composerDraftTarget={composerDraftTarget}
          onClose={onClose}
        />
      </DialogPopup>
    </Dialog>
  );
}
