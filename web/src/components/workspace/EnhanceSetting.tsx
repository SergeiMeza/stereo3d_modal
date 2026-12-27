"use client";

/**
 * "Make your video sharper first?" (owner 2026-12-27): asked once in a
 * popup when a video below 1080p has been checked, and kept as a card on
 * Overview: ask later, watch it being made, or go back to the original.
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
import { track } from "@/lib/analytics";
import type { EnhanceChoice, EnhanceInfo, Project } from "@/lib/api/types";
import { useGateway } from "@/lib/api/useGateway";
import { enhanceAsks, enhanceMinutes, enhancePercent, enhanceRunning } from "@/lib/enhance";
import { useT } from "@/lib/i18n/I18nProvider";

function useEnhance(project: Project, onSaved: (p: Project) => void) {
  const gateway = useGateway();
  const t = useT();
  const [saving, setSaving] = useState<EnhanceChoice | null>(null);
  const [error, setError] = useState<string | null>(null);
  async function choose(choice: EnhanceChoice): Promise<void> {
    if (saving !== null) return;
    setSaving(choice);
    setError(null);
    try {
      onSaved(await gateway.enhanceProject(project.project_id, choice));
      track(choice === "enhance" ? "enhance_chosen" : "enhance_original");
    } catch {
      setError(t("workspace.enhance.saveError"));
    } finally {
      setSaving(null);
    }
  }
  return { saving, error, choose };
}

function sizes(e: EnhanceInfo): { from: string; to: string } {
  return { from: `${e.from_short_side}p`, to: `${e.to_short_side}p` };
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
  if (!e || !enhanceAsks(project)) return null;
  return (
    <Dialog open onOpenChange={(open) => (open ? undefined : void choose("original"))}>
      <DialogContent data-testid="enhance-prompt" className="sm:max-w-md">
        <DialogHeader>
          <DialogTitle>{t("workspace.enhance.prompt.title")}</DialogTitle>
          <DialogDescription>{t("workspace.enhance.prompt.body", sizes(e))}</DialogDescription>
        </DialogHeader>
        <ul className="flex list-disc flex-col gap-1 ps-5 text-sm text-fg-muted">
          <li>
            {t("workspace.enhance.prompt.time", { minutes: enhanceMinutes(project.probe?.num_frames ?? 0) })}
          </li>
          <li>{t("workspace.enhance.prompt.kept")}</li>
        </ul>
        {error !== null && (
          <p role="alert" className="text-xs text-destructive">
            {error}
          </p>
        )}
        <DialogFooter>
          <Button variant="outline" disabled={saving !== null} onClick={() => void choose("original")}>
            {t("workspace.enhance.keepOriginal")}
          </Button>
          <Button disabled={saving !== null} onClick={() => void choose("enhance")}>
            {t("workspace.enhance.make")}
          </Button>
        </DialogFooter>
      </DialogContent>
    </Dialog>
  );
}

/** The switch, on Overview; also shown in place of a step while the copy
 * is being made. */
export function EnhanceCard({ project, onProjectChanged }: EnhanceProps): JSX.Element | null {
  const t = useT();
  const { saving, error, choose } = useEnhance(project, onProjectChanged);
  const e = project.enhance;
  if (!e || project.sample) return null;
  const running = enhanceRunning(project);
  const ready = e.state === "succeeded";
  if (!ready && !running && !e.available) return null;
  const failed = e.state === "failed" && e.choice === "enhance";
  const text = running
    ? t("workspace.enhance.card.running")
    : failed
      ? t("workspace.enhance.card.failed")
      : e.in_use
        ? t("workspace.enhance.card.using", sizes(e))
        : ready
          ? t("workspace.enhance.card.ready", sizes(e))
          : t("workspace.enhance.card.offer", sizes(e));
  const pct = enhancePercent(e);
  return (
    <section
      data-testid="enhance-card"
      className="flex flex-col gap-2.5 rounded-xl border border-edge bg-surface-1 p-4"
    >
      <h3 className="text-sm font-medium text-fg">{t("workspace.enhance.card.title")}</h3>
      <p className="text-sm text-fg-muted">{text}</p>
      {running ? (
        <div className="flex items-center gap-3">
          <Progress value={pct} aria-label={t("workspace.enhance.card.title")} className="flex-1" />
          <span className="font-mono text-xs text-fg-muted">{pct}%</span>
        </div>
      ) : null}
      {ready ? (
        <div role="group" aria-label={t("workspace.enhance.card.title")} className="flex flex-wrap gap-2">
          {(["enhance", "original"] as const).map((c) => {
            const on = (c === "enhance") === e.in_use;
            return (
              <Button
                key={c}
                size="sm"
                variant={on ? "default" : "outline"}
                aria-pressed={on}
                disabled={saving !== null}
                onClick={() => (on ? undefined : void choose(c))}
              >
                {t(c === "enhance" ? "workspace.enhance.useSharper" : "workspace.enhance.useOriginal")}
              </Button>
            );
          })}
        </div>
      ) : (
        <Button
          size="sm"
          variant="outline"
          className="w-fit"
          disabled={saving !== null}
          onClick={() => void choose(running ? "original" : "enhance")}
        >
          {t(running ? "workspace.enhance.useOriginal" : failed ? "workspace.enhance.retry" : "workspace.enhance.make")}
        </Button>
      )}
      {error !== null && (
        <p role="alert" className="text-xs text-destructive">
          {error}
        </p>
      )}
    </section>
  );
}
