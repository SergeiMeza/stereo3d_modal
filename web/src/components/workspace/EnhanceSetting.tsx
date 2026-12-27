"use client";

/**
 * "Make your video sharper first?" (owner 2026-12-27): asked once in a
 * popup when a video up to 1080p has been checked, with the size to make it, and
 * kept as a card on Overview: pick a size later, watch it being made, or go
 * back to the original.
 * Every answer is saved at once (POST /v1/projects/{id}/enhance).
 */

import { useState } from "react";
import type { JSX } from "react";

import { Button } from "@/components/ui/button";
import {
  Dialog,
  DialogContent,
  DialogDescription,
  DialogFooter,
  DialogHeader,
  DialogTitle,
} from "@/components/ui/dialog";
import { Progress } from "@/components/ui/progress";
import { ToggleGroup, ToggleGroupItem } from "@/components/ui/toggle-group";
import { track } from "@/lib/analytics";
import type { EnhanceChoice, EnhanceInfo, Project } from "@/lib/api/types";
import { useGateway } from "@/lib/api/useGateway";
import { enhanceAsks, enhanceMinutes, enhancePercent, enhanceRunning, sizeName } from "@/lib/enhance";
import { useT } from "@/lib/i18n/I18nProvider";

function useEnhance(project: Project, onSaved: (p: Project) => void) {
  const gateway = useGateway();
  const t = useT();
  const [saving, setSaving] = useState(false);
  const [error, setError] = useState<string | null>(null);
  async function choose(choice: EnhanceChoice, size?: number): Promise<void> {
    if (saving) return;
    setSaving(true);
    setError(null);
    try {
      onSaved(await gateway.enhanceProject(project.project_id, choice, size));
      track(choice === "enhance" ? "enhance_chosen" : "enhance_original");
    } catch {
      setError(t("workspace.enhance.saveError"));
    } finally {
      setSaving(false);
    }
  }
  return { saving, error, choose };
}

const ORIGINAL = "original";

/** The sizes as one segmented control; `original` adds the upload's own. */
function SizePicker({
  e,
  value,
  original,
  disabled,
  onPick,
}: {
  e: EnhanceInfo;
  value: string;
  original: boolean;
  disabled: boolean;
  onPick: (value: string) => void;
}): JSX.Element {
  const t = useT();
  return (
    <ToggleGroup
      type="single"
      value={value}
      disabled={disabled}
      aria-label={t("workspace.enhance.size")}
      className="max-w-full flex-wrap"
      onValueChange={(v) => (v === "" || v === value ? undefined : onPick(v))}
    >
      {original ? (
        <ToggleGroupItem value={ORIGINAL}>
          {t("workspace.enhance.originalSize", { size: sizeName(e.from_short_side) })}
        </ToggleGroupItem>
      ) : null}
      {e.sizes.map((s) => (
        <ToggleGroupItem key={s} value={String(s)}>
          {sizeName(s)}
        </ToggleGroupItem>
      ))}
    </ToggleGroup>
  );
}

interface EnhanceProps {
  project: Project;
  onProjectChanged: (p: Project) => void;
}

/** The question, once. Closing it any way keeps the original, so the first
 * preview never waits for nothing; the card still offers it. */
export function EnhancePrompt({ project, onProjectChanged }: EnhanceProps): JSX.Element | null {
  const t = useT();
  const { saving, error, choose } = useEnhance(project, onProjectChanged);
  const e = project.enhance;
  const [picked, setPicked] = useState<string | null>(null);
  if (!e || !enhanceAsks(project)) return null;
  const size = Number(picked ?? e.sizes[0]);
  return (
    <Dialog open onOpenChange={(open) => (open ? undefined : void choose("original"))}>
      <DialogContent data-testid="enhance-prompt" className="sm:max-w-md">
        <DialogHeader>
          <DialogTitle>{t("workspace.enhance.prompt.title")}</DialogTitle>
          <DialogDescription>{t("workspace.enhance.prompt.body", { from: sizeName(e.from_short_side) })}</DialogDescription>
        </DialogHeader>
        <div className="flex flex-col gap-2">
          <span className="text-sm text-fg">{t("workspace.enhance.size")}</span>
          <SizePicker e={e} value={String(size)} original={false} disabled={saving} onPick={setPicked} />
        </div>
        <ul className="flex list-disc flex-col gap-1 ps-5 text-sm text-fg-muted">
          <li>
            {t("workspace.enhance.prompt.time", { minutes: enhanceMinutes(project.probe?.num_frames ?? 0, e.from_short_side) })}
          </li>
          {size > 1080 ? <li>{t("workspace.enhance.prompt.price", { size: sizeName(size) })}</li> : null}
          <li>{t("workspace.enhance.prompt.kept")}</li>
        </ul>
        {error !== null && (
          <p role="alert" className="text-xs text-destructive">
            {error}
          </p>
        )}
        <DialogFooter>
          <Button variant="outline" disabled={saving} onClick={() => void choose("original")}>
            {t("workspace.enhance.keepOriginal")}
          </Button>
          <Button disabled={saving} onClick={() => void choose("enhance", size)}>
            {t("workspace.enhance.make")}
          </Button>
        </DialogFooter>
      </DialogContent>
    </Dialog>
  );
}

/** The switch, on Overview; also shown in place of a step while the copy
 * is being made. Picking a size makes it, or goes back to it. */
export function EnhanceCard({ project, onProjectChanged }: EnhanceProps): JSX.Element | null {
  const t = useT();
  const { saving, error, choose } = useEnhance(project, onProjectChanged);
  const e = project.enhance;
  if (!e || project.sample) return null;
  const running = enhanceRunning(project);
  if (!running && !e.available && e.state !== "succeeded") return null;
  const from = sizeName(e.from_short_side);
  const size = sizeName(e.short_side || e.sizes[0]);
  const text = running
    ? t("workspace.enhance.card.running", { size })
    : e.state === "failed" && e.choice === "enhance"
      ? t("workspace.enhance.card.failed")
      : e.in_use
        ? t("workspace.enhance.card.using", { size })
        : t("workspace.enhance.card.offer", { from });
  const pct = enhancePercent(e);
  return (
    <section
      data-testid="enhance-card"
      className="flex flex-col gap-2.5 rounded-xl border border-edge bg-surface-1 p-4"
    >
      <h3 className="text-sm font-medium text-fg">{t("workspace.enhance.card.title")}</h3>
      <p className="text-sm text-fg-muted">{text}</p>
      {running ? (
        <>
          <div className="flex items-center gap-3">
            <Progress value={pct} aria-label={t("workspace.enhance.card.title")} className="flex-1" />
            <span className="font-mono text-xs text-fg-muted">{pct}%</span>
          </div>
          <Button size="sm" variant="outline" className="w-fit" disabled={saving} onClick={() => void choose("original")}>
            {t("workspace.enhance.useOriginal")}
          </Button>
        </>
      ) : (
        <SizePicker
          e={e}
          value={e.in_use ? String(e.short_side) : ORIGINAL}
          original
          disabled={saving}
          onPick={(v) => void (v === ORIGINAL ? choose("original") : choose("enhance", Number(v)))}
        />
      )}
      {error !== null && (
        <p role="alert" className="text-xs text-destructive">
          {error}
        </p>
      )}
    </section>
  );
}
