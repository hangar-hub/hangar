import { describe, expect, it } from "vitest";
import type { Job } from "@/api/types";
import { pullingByPath, pullingLabel } from "./TreePage";

const job = (j: Partial<Job>): Job =>
  ({
    id: "1",
    kind: "pull.file",
    status: "running",
    attempts: 0,
    max_attempts: 3,
    created_at: "2026-12-15T00:00:00Z",
    progress: { bytes_done: 0, bytes_total: 0, files_done: 0, files_total: 0, rate: 0 },
    payload: { repo: "unsloth/m", path: "q4/a.gguf" },
    ...j,
  }) as Job;

describe("pullingByPath", () => {
  it("keeps the active pull.file Jobs of the Repo by path", () => {
    const m = pullingByPath(
      [
        job({}),
        job({ id: "2", status: "succeeded", payload: { repo: "unsloth/m", path: "q4/b.gguf" } }),
        job({ id: "3", payload: { repo: "other/m", path: "q4/c.gguf" } }),
        job({ id: "4", kind: "pull", payload: { repo: "unsloth/m" } }),
      ],
      "unsloth/m",
    );
    expect([...m.keys()]).toEqual(["q4/a.gguf"]);
  });
});

describe("pullingLabel", () => {
  it("shows the percentage once the size is known", () => {
    const p = { bytes_done: 68, bytes_total: 100, files_done: 0, files_total: 1, rate: 1 };
    expect(pullingLabel(job({ progress: p }))).toBe("Pulling 68%");
  });
  it("shows a queued Pull", () => {
    expect(pullingLabel(job({ status: "pending" }))).toBe("Pull queued");
  });
});
