/**
 * The sharper copy of a small upload (owner 2026-12-27): up to 1080p the
 * gateway says `enhance` with the sizes on offer, the page asks once ("Make it sharper first?"),
 * and Overview keeps the switch. Free, and only when the person asks; the
 * upload is never changed. Absent `enhance` = nothing shows anywhere.
 */

import type { EnhanceInfo, Project } from "@/lib/api/types";

/** The question waits for an answer (the first preview waits with it). */
export function enhanceAsks(project: Pick<Project, "enhance">): boolean {
  return project.enhance?.available === true && project.enhance.state === "asked" && project.enhance.choice === "";
}

/** The copy the person asked for is being made: previews and conversions
 * wait for it. */
export function enhanceRunning(project: Pick<Project, "enhance">): boolean {
  return project.enhance?.state === "running" && project.enhance.choice === "enhance";
}

export function enhancePercent(e: EnhanceInfo): number {
  return Math.round(Math.min(Math.max(e.progress ?? 0, 0), 1) * 100);
}

/** "1080p", "1440p", "4K". */
export function sizeName(shortSide: number): string {
  return shortSide === 2160 ? "4K" : `${shortSide}p`;
}

/** About how long the copy takes, in whole minutes: a start of about a
 * minute, then the frames (measured 2026-12-27 on the test server; a
 * 1080p video has over twice the picture to work through). */
export function enhanceMinutes(frames: number, fromShortSide: number): number {
  const fps = fromShortSide >= 1080 ? 6 : 20;
  return Math.max(2, Math.ceil(1.25 + frames / fps / 60));
}
