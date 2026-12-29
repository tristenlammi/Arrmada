// @vitest-environment jsdom
import { afterEach, beforeEach, expect, it, vi } from "vitest";
import { cleanup, fireEvent, render, screen, waitFor } from "@testing-library/react";
import type { Series } from "../../lib/api";

const { imp } = vi.hoisted(() => ({ imp: vi.fn() }));
vi.mock("../../lib/seriesApi", () => ({ seriesApi: { seriesManualImport: imp } }));
vi.mock("../../components/ImportSourcePicker", () => ({ ImportSourcePicker: () => null }));
vi.mock("../../lib/manualImportApi", () => ({ manualImportApi: { list: () => Promise.resolve({ candidates: [
  { path: "/d/Show.S01E02.mkv", filename: "Show.S01E02.mkv", season: 1, episode: 2, size_bytes: 1e9 },
  { path: "/d/Folge.mkv", filename: "Folge.mkv", season: 0, episode: 0, size_bytes: 1e9 },
] }) } }));
import { ManualImportModal } from "./ManualImportModal";

beforeEach(() => { imp.mockReset(); imp.mockResolvedValue({ status: "imported" }); });
afterEach(cleanup);

const open = () => render(<ManualImportModal series={{ id: 7, title: "Show" } as Series} onClose={vi.fn()} onImported={vi.fn()} onBackground={vi.fn()} />);

it("imports a file as its name reads when nothing was changed", async () => {
  open();
  await screen.findByText("Show.S01E02.mkv");
  fireEvent.click(screen.getAllByRole("button", { name: "Import" })[0]);
  await waitFor(() => expect(imp).toHaveBeenCalledWith(7, "/d/Show.S01E02.mkv", undefined));
});

it("needs a season and episode for a file whose name says neither, and sends the choice", async () => {
  open();
  await screen.findByText("Folge.mkv");
  const button = () => screen.getAllByRole("button", { name: "Import" })[1] as HTMLButtonElement;
  expect(button().disabled).toBe(true);
  fireEvent.change(screen.getByLabelText("Season for Folge.mkv"), { target: { value: "2" } });
  fireEvent.change(screen.getByLabelText("Episode for Folge.mkv"), { target: { value: "3-4" } });
  fireEvent.change(screen.getByLabelText("Quality for Folge.mkv"), { target: { value: "1080p WEB-DL" } });
  fireEvent.click(button());
  await waitFor(() => expect(imp).toHaveBeenCalledWith(7, "/d/Folge.mkv", { season: 2, episodes: [3, 4], quality: "1080p WEB-DL" }));
});
