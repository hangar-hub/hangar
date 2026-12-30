import { describe, expect, it } from "vitest";
import type { TreeEntry } from "@/api/types";
import { sizeLabel } from "./TreePage";

const entry = (e: Partial<TreeEntry>): TreeEntry =>
  ({ path: "x", type: "directory", size: 0, oid: "", present: true, ...e }) as TreeEntry;

describe("sizeLabel", () => {
  it("shows a file's size", () => {
    expect(sizeLabel(entry({ type: "file", size: 2048 }))).toBe("2.0 KiB");
  });
  it("shows a folder's total when all of it is held", () => {
    expect(sizeLabel(entry({ size: 2048, held_size: 2048 }))).toBe("2.0 KiB");
  });
  it("shows how much of a Partial mirror folder is held", () => {
    expect(sizeLabel(entry({ size: 4096, held_size: 1024 }))).toBe("1.0 KiB of 4.0 KiB");
  });
  it("shows Unknown for a folder too large to sum", () => {
    expect(sizeLabel(entry({ size: 0 }))).toBe("Unknown");
  });
});
