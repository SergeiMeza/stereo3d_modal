/**
 * Owner 2026-12-27: the first preview starts by itself and takes the one
 * free preview, so "free previews used" is true while it's being made. The
 * plans sheet must not cover it: not then, nor when they come back to it.
 */
import { act, cleanup, fireEvent, render, screen, waitFor } from "@testing-library/react";
import { http, HttpResponse } from "msw";
import { afterAll, afterEach, beforeAll, beforeEach, expect, it, vi } from "vitest";

import type { Conversion, Project } from "@/lib/api/types";
import { resetPricingCache } from "@/lib/api/usePricing";
import { AuthProvider } from "@/lib/auth";
import { mockDb } from "@/mocks/handlers";
import { server } from "@/mocks/server";

import projectFixture from "../../../fixtures/project.json";

import { clearStepQuotes } from "./checkoutStore";
import { LifelikePreviewPanel } from "./LifelikePreviewPanel";

const trigger = vi.hoisted(() => vi.fn());
vi.mock("@/components/plans/PlansSheet", () => ({
  usePlansSheet: (on: boolean) => {
    trigger(on);
    return { open: false, close: () => {} };
  },
  PlansSheet: () => null,
}));

const PID = (projectFixture as { project_id: string }).project_id;

const GATEWAY = process.env.NEXT_PUBLIC_GATEWAY_URL ?? "http://localhost:8787";

beforeAll(() => server.listen({ onUnhandledRequest: "bypass" }));
beforeEach(() => {
  mockDb.tierPricing = true;
  mockDb.pro = false;
  mockDb.freePreviews = { used: 1, dayUsed: 1, introUsed: true };
  mockDb.gpuWaitPolls = Number.MAX_SAFE_INTEGER;
  resetPricingCache();
  trigger.mockClear();
  server.use(
    http.get(`${GATEWAY}/v1/conversions/:id/downloads`, () =>
      HttpResponse.json({ downloads: { sbs: "https://example.test/p.mp4" }, expires_in: 3600 }),
    ),
  );
});
afterEach(() => {
  cleanup();
  server.resetHandlers();
  act(() => clearStepQuotes());
  mockDb.reset();
  resetPricingCache();
});
afterAll(() => server.close());

function preview(state: Conversion["state"]): Conversion {
  return {
    conversion_id: "auto1", state, kind: "video", project_id: PID, step: "lifelike_preview", method: "lifelike",
    params: { preset: "1080p", formats: ["sbs", "mvhevc"], from_frame: 49, to_frame: 169 },
    quote: { amount_cents: 0, currency: "usd" }, progress: 0.4,
    created_at: "2026-12-27T03:00:00Z", updated_at: "2026-12-27T03:00:00Z",
  } as Conversion;
}

function show(conversions: Conversion[]) {
  const p = mockDb.projects.get(PID)!;
  p.method = "lifelike";
  for (const c of conversions) mockDb.conversions.set(c.conversion_id, structuredClone(c));
  const project = structuredClone({ ...p, conversions }) as Project;
  render(
    <AuthProvider>
      <LifelikePreviewPanel project={project} onProjectChanged={() => {}} />
    </AuthProvider>,
  );
}

it("without a preview here, used-up free previews bring the plans sheet", async () => {
  show([]);
  await waitFor(() => expect(trigger).toHaveBeenLastCalledWith(true), { timeout: 4000 });
});

it.each(["processing", "succeeded"] as const)("the first preview, %s: no plans sheet over it", async (state) => {
  show([preview(state)]);
  if (state === "processing") expect((await screen.findByTestId("preview-unfinished")).textContent).toContain("being made");
  await new Promise((r) => setTimeout(r, 1500)); // the quote is in by now
  expect(trigger).not.toHaveBeenCalledWith(true);
});

it("a finished preview: the sheet waits until it has played through once", async () => {
  show([preview("succeeded")]);
  const video = (await screen.findByTestId("lifelike-preview-video", {}, { timeout: 4000 })) as HTMLVideoElement;
  Object.defineProperty(video, "duration", { configurable: true, value: 5 });
  const at = (t: number) => {
    Object.defineProperty(video, "currentTime", { configurable: true, value: t });
    fireEvent.timeUpdate(video);
  };
  await new Promise((r) => setTimeout(r, 1200)); // the quote is in by now
  at(1);
  at(4.8);
  expect(trigger).not.toHaveBeenCalledWith(true);
  at(0.2); // looped
  await waitFor(() => expect(trigger).toHaveBeenLastCalledWith(true));
});

it("a finished preview: the sheet comes when they set up another one", async () => {
  show([preview("succeeded")]);
  const quick = await screen.findByText("Quick look");
  await new Promise((r) => setTimeout(r, 1200));
  expect(trigger).not.toHaveBeenCalledWith(true);
  fireEvent.click(quick);
  await waitFor(() => expect(trigger).toHaveBeenLastCalledWith(true), { timeout: 4000 });
});
