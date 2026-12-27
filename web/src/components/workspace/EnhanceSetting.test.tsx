/**
 * The sharper copy (owner 2026-12-27): asked once, free, never charged or
 * started without a yes; the switch stays on Overview; nothing shows when
 * the gateway says nothing.
 */

import { cleanup, fireEvent, render, screen, waitFor, within } from "@testing-library/react";
import { afterAll, afterEach, beforeAll, describe, expect, it, vi } from "vitest";

import type { EnhanceInfo, Project } from "@/lib/api/types";
import { AuthProvider } from "@/lib/auth";
import { enhanceMinutes, sizeName } from "@/lib/enhance";
import { mockDb } from "@/mocks/handlers";
import { server } from "@/mocks/server";

import projectFixture from "../../../fixtures/project.json";

import { EnhanceCard, EnhancePrompt } from "./EnhanceSetting";
import { overviewSteps } from "./OverviewSteps";

beforeAll(() => server.listen({ onUnhandledRequest: "error" }));
afterEach(() => {
  cleanup();
  server.resetHandlers();
  mockDb.reset();
});
afterAll(() => server.close());

const PID = (projectFixture as unknown as Project).project_id;
const ASKED: EnhanceInfo = {
  available: true, choice: "", state: "asked", in_use: false, from_short_side: 720, sizes: [1080, 1440], short_side: 0,
};

function small(over: Partial<EnhanceInfo> | null): Project {
  const p = mockDb.projects.get(PID)!;
  p.method = "lifelike";
  p.probe = { ...p.probe!, width: 1280, height: 720 };
  if (over) p.enhance = { ...ASKED, ...over };
  return structuredClone(p);
}

function show(project: Project, onChanged = vi.fn()) {
  render(
    <AuthProvider>
      <EnhancePrompt project={project} onProjectChanged={onChanged} />
      <EnhanceCard project={project} onProjectChanged={onChanged} />
    </AuthProvider>,
  );
  return onChanged;
}

describe("the question", () => {
  it("says what it does and starts only on yes", async () => {
    const onChanged = show(small({}));
    const box = screen.getByTestId("enhance-prompt");
    expect(box.textContent).toContain("Your video is 720p. We can make a sharper, larger version and use it for your 3D. It's free.");
    fireEvent.click(within(box).getByRole("button", { name: "Make it sharper" }));
    await waitFor(() => expect(onChanged).toHaveBeenCalled());
    expect(onChanged.mock.calls[0][0].enhance).toMatchObject({ choice: "enhance", state: "running", short_side: 1080 });
  });

  it("makes the picked size, and says the larger 3D costs more", async () => {
    const onChanged = show(small({}));
    const box = screen.getByTestId("enhance-prompt");
    expect(box.textContent).not.toContain("costs more");
    fireEvent.click(within(box).getByRole("radio", { name: "1440p" }));
    expect(box.textContent).toContain("Making 3D at 1440p costs more than at 1080p.");
    fireEvent.click(within(box).getByRole("button", { name: "Make it sharper" }));
    await waitFor(() => expect(onChanged).toHaveBeenCalled());
    expect(onChanged.mock.calls[0][0].enhance).toMatchObject({ state: "running", short_side: 1440 });
  });

  it("closing it keeps the original", async () => {
    const onChanged = show(small({}));
    fireEvent.keyDown(screen.getByTestId("enhance-prompt"), { key: "Escape" });
    await waitFor(() => expect(onChanged).toHaveBeenCalled());
    expect(onChanged.mock.calls[0][0].enhance).toMatchObject({ choice: "original", state: "" });
  });

  it.each([
    ["nothing to offer", null],
    ["answered", { choice: "original", state: "" }],
    ["went unanswered", { state: "" }],
    ["being made", { choice: "enhance", state: "running" }],
  ] as const)("isn't asked: %s", (_, over) => {
    show(small(over));
    expect(screen.queryByTestId("enhance-prompt")).toBeNull();
  });
});

describe("the card", () => {
  it("shows nothing when the gateway says nothing", () => {
    show(small(null));
    expect(screen.queryByTestId("enhance-card")).toBeNull();
  });

  it("switches between the original and the sizes", async () => {
    const onChanged = show(small({ choice: "enhance", state: "succeeded", in_use: true, short_side: 1080 }));
    const card = screen.getByTestId("enhance-card");
    expect(card.textContent).toContain("Your 3D is made from the sharper 1080p version.");
    expect(within(card).getByRole("radio", { name: "1080p" }).getAttribute("aria-checked")).toBe("true");
    fireEvent.click(within(card).getByRole("radio", { name: "Original · 720p" }));
    await waitFor(() => expect(onChanged).toHaveBeenCalledTimes(1));
    expect(onChanged.mock.calls[0][0].enhance).toMatchObject({ choice: "original", in_use: false });
    fireEvent.click(within(card).getByRole("radio", { name: "1440p" }));
    await waitFor(() => expect(onChanged).toHaveBeenCalledTimes(2));
    expect(onChanged.mock.calls[1][0].enhance).toMatchObject({ state: "running", short_side: 1440 });
  });

  it("shows how far it is, and says when it failed", () => {
    show(small({ choice: "enhance", state: "running", short_side: 1440, progress: 0.42 }));
    expect(screen.getByTestId("enhance-card").textContent).toContain("42%");
    cleanup();
    show(small({ choice: "enhance", state: "failed", short_side: 1440 }));
    expect(screen.getByTestId("enhance-card").textContent).toContain("so your 3D uses your original");
    expect(screen.getByRole("radio", { name: "Original · 720p" }).getAttribute("aria-checked")).toBe("true");
  });
});

it("the steps wait for the sharper video and offer no run meanwhile", () => {
  const p = small({ choice: "enhance", state: "running", progress: 0.4 });
  p.conversions = [];
  const cur = overviewSteps(p).find((s) => s.state === "current");
  expect(cur).toMatchObject({ tab: "preview", status: "Making it sharper… 40%" });
  expect(cur?.action).toBeUndefined();
});

it("the time it gives is whole minutes", () => {
  expect(enhanceMinutes(300, 720)).toBe(2);
  expect(enhanceMinutes(14400, 720)).toBe(14);
  expect(sizeName(2160)).toBe("4K");
});
