import { fireEvent, render, screen, waitFor } from "@testing-library/react";
import { MemoryRouter } from "react-router-dom";
import { beforeEach, describe, expect, it, vi } from "vitest";

const mocks = vi.hoisted(() => ({
  postOnboardingSyncSession: vi.fn(),
  getOnboardingSyncSession: vi.fn(),
  postOnboardingComplete: vi.fn(),
  navigate: vi.fn(),
}));

vi.mock("../../../api", () => ({
  ApiError: class ApiError extends Error {
    readonly status: number;

    constructor(status: number) {
      super(`API error: ${status}`);
      this.status = status;
    }
  },
  postOnboardingSyncSession: mocks.postOnboardingSyncSession,
  getOnboardingSyncSession: mocks.getOnboardingSyncSession,
  postOnboardingComplete: mocks.postOnboardingComplete,
}));

// Real timers with a 10ms poll keep the adoption test deterministic without
// fake-timer/act interleaving.
vi.mock("../../../onboardingSync/sessionModel", async (importOriginal) => {
  const actual = await importOriginal<typeof import("../../../onboardingSync/sessionModel")>();
  return { ...actual, SESSION_POLL_MS: 10 };
});

vi.mock("react-router-dom", async () => {
  const actual = await vi.importActual<typeof import("react-router-dom")>("react-router-dom");
  return { ...actual, useNavigate: () => mocks.navigate };
});

import SessionSubmitStep from "../SessionSubmitStep";

function view(overrides: Record<string, unknown> = {}) {
  return {
    session_id: "sess-1",
    state: "dispatching",
    shell_ready: true,
    provider: "coros",
    binding_revision: 1,
    anchor_day: "2026-11-17",
    retry_count: 0,
    stages: [],
    readiness: {
      shell_ready: true,
      recent_data: "pending",
      recent_analysis: "not_started",
      extended_data: "not_started",
      historical_data: "not_started",
      historical_analysis: "not_started",
      auxiliary: "not_started",
    },
    created_at: "2026-11-17T00:00:00Z",
    updated_at: "2026-11-17T00:00:00Z",
    ...overrides,
  };
}

function renderStep(onBindWatch = () => {}) {
  return render(
    <MemoryRouter>
      <SessionSubmitStep userId="user-1" onBindWatch={onBindWatch} />
    </MemoryRouter>,
  );
}

beforeEach(() => {
  localStorage.clear();
  vi.clearAllMocks();
});

describe("SessionSubmitStep", () => {
  it("creates the session, completes profile-only and enters home once shell_ready", async () => {
    localStorage.clear();
    mocks.postOnboardingSyncSession.mockResolvedValue({ ok: true, status: 200, data: view() });
    mocks.postOnboardingComplete.mockResolvedValue({ ok: true, status: 200, data: { state: "complete" } });

    renderStep();

    await waitFor(() => expect(mocks.postOnboardingSyncSession).toHaveBeenCalledWith(false));
    // Profile-only completion: no run_id is submitted to the legacy finalizer.
    await waitFor(() => expect(mocks.postOnboardingComplete).toHaveBeenCalledTimes(1));
    expect(mocks.postOnboardingComplete.mock.calls[0]).toHaveLength(0);
    await waitFor(() => expect(mocks.navigate).toHaveBeenCalledWith("/", { replace: true }));
    // The session flow keeps no local full-run pointers (换设备不重建).
    expect(localStorage.getItem("stride:onboarding-run:user-1")).toBeNull();
    expect(localStorage.getItem("stride:onboarding-start-key:user-1")).toBeNull();
  });

  it("reports creation failure honestly and retries the create", async () => {
    mocks.postOnboardingSyncSession
      .mockResolvedValueOnce({ ok: false, status: 500, data: { error: "internal error" } })
      .mockResolvedValueOnce({ ok: true, status: 200, data: view() });
    mocks.postOnboardingComplete.mockResolvedValue({ ok: true, status: 200, data: { state: "complete" } });

    renderStep();

    expect(await screen.findByText("同步任务创建失败")).toBeInTheDocument();
    expect(screen.getByText("暂时无法确认同步是否启动，可以安全重试。")).toBeInTheDocument();

    fireEvent.click(screen.getByRole("button", { name: "重试创建" }));

    await waitFor(() => expect(mocks.postOnboardingSyncSession).toHaveBeenCalledTimes(2));
    await waitFor(() => expect(mocks.navigate).toHaveBeenCalledWith("/", { replace: true }));
  });

  it("lets the user return to watch binding if the watch was disconnected", async () => {
    mocks.postOnboardingSyncSession.mockResolvedValue({ ok: false, status: 409, data: { error: "no_watch_provider" } });
    const onBindWatch = vi.fn();

    renderStep(onBindWatch);

    expect(await screen.findByRole("alert")).toHaveTextContent("尚未绑定手表，请返回绑表。");
    fireEvent.click(screen.getByRole("button", { name: "返回绑表" }));
    expect(onBindWatch).toHaveBeenCalledTimes(1);
    expect(mocks.postOnboardingComplete).not.toHaveBeenCalled();
  });

  it("completes the profile when watch sync is disabled", async () => {
    mocks.postOnboardingSyncSession.mockResolvedValue({ ok: false, status: 403, data: { error: "sync_disabled" } });
    mocks.postOnboardingComplete.mockResolvedValue({ ok: true, status: 200, data: { state: "complete" } });

    renderStep();

    expect(await screen.findByRole("heading", { name: "完成个人资料" })).toBeInTheDocument();
    expect(screen.queryByText("创建首次同步任务")).toBeNull();
    await waitFor(() => expect(mocks.postOnboardingComplete).toHaveBeenCalledWith());
    expect(mocks.navigate).toHaveBeenCalledWith("/", { replace: true });
  });

  it("surfaces other forbidden requests as sync creation errors", async () => {
    mocks.postOnboardingSyncSession.mockResolvedValue({ ok: false, status: 403, data: {} });

    renderStep();

    expect(await screen.findByRole("alert")).toHaveTextContent("同步任务创建失败，请重试。");
    expect(mocks.postOnboardingComplete).not.toHaveBeenCalled();
  });

  it("keeps completion retryable when entering the app fails", async () => {
    mocks.postOnboardingSyncSession.mockResolvedValue({ ok: true, status: 200, data: view() });
    mocks.postOnboardingComplete.mockResolvedValue({ ok: false, status: 409, data: { error: "onboarding run is not ready" } });

    renderStep();

    const alert = await screen.findByRole("alert");
    // Server error strings surface as-is (parity with the legacy flow).
    expect(alert.textContent).toContain("onboarding run is not ready");
    expect(mocks.navigate).not.toHaveBeenCalled();

    mocks.postOnboardingComplete.mockResolvedValue({ ok: true, status: 200, data: { state: "complete" } });
    fireEvent.click(screen.getByRole("button", { name: "重试进入 STRIDE" }));

    await waitFor(() => expect(mocks.navigate).toHaveBeenCalledWith("/", { replace: true }));
  });

  it("adopts a not-yet-persisted session by polling the read-only view until shell_ready", async () => {
    mocks.postOnboardingSyncSession.mockResolvedValue({ ok: true, status: 200, data: view({ shell_ready: false, state: "dispatching" }) });
    mocks.getOnboardingSyncSession
      .mockResolvedValueOnce(view({ shell_ready: false, state: "dispatching" }))
      .mockResolvedValueOnce(view({ shell_ready: true, state: "dispatching" }));
    mocks.postOnboardingComplete.mockResolvedValue({ ok: true, status: 200, data: { state: "complete" } });

    renderStep();

    expect(await screen.findByText("正在确认首次同步任务的状态。")).toBeInTheDocument();
    expect(mocks.postOnboardingComplete).not.toHaveBeenCalled();

    await waitFor(() => expect(mocks.getOnboardingSyncSession).toHaveBeenCalledTimes(2));
    await waitFor(() => expect(mocks.navigate).toHaveBeenCalledWith("/", { replace: true }));
  }, 10_000);
});
