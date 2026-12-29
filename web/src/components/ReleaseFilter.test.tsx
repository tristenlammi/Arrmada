// @vitest-environment jsdom
import { afterEach, describe, expect, it, vi } from "vitest";
import { cleanup, fireEvent, render, screen } from "@testing-library/react";
import { ReleaseSearchModal } from "./ReleaseSearchModal";
import { matchesWords } from "./ReleaseFilter";
import type { RankedRelease, ReleaseList } from "../lib/api";

afterEach(cleanup);

const rel = (title: string, over: Partial<RankedRelease> = {}): RankedRelease =>
  ({ title, indexer: "x", token: title, size_gb: 5, seeders: 4, summary: "1080p", eligible: true, recommended: false, ...over });
const list: ReleaseList = {
  profile: "p",
  releases: [rel("Film.2021.1080p.WEB-DL.x265-FLUX"), rel("Film.2021.1080p.WEB-DL.x265-NTb")],
  others: [rel("Filme.2021.1080p.WEB-DL.x265-FLUX", { eligible: false, reject_reason: "Not recognised as Film" }), rel("Other.Thing-ABC", { eligible: false })],
};

describe("release filter", () => {
  it("needs every word, whatever separates them", () => {
    const r = rel("Film.2021.2160p.WEB-DL.DDP5.1.x265-FLUX", { indexer: "TL", summary: "4K · WEB-DL" });
    expect(matchesWords(r, "flux 2160p")).toBe(true);
    expect(matchesWords(r, "web-dl")).toBe(true);
    expect(matchesWords(r, "-FLUX tl")).toBe(true);
    expect(matchesWords(r, "flux 1080p")).toBe(false);
    expect(matchesWords(r, "  ")).toBe(true);
  });

  it("narrows the results to a group and clears again", async () => {
    render(<ReleaseSearchModal title="Film" fetchReleases={() => Promise.resolve(list)} onGrab={vi.fn()} onClose={vi.fn()} />);
    const box = await screen.findByLabelText("Filter these results");
    fireEvent.change(box, { target: { value: "ntb" } });
    expect(screen.queryByText(/x265-FLUX/)).toBeNull();
    expect(screen.getByText(/x265-NTb/)).toBeTruthy();
    fireEvent.change(box, { target: { value: "nobody" } });
    fireEvent.click(screen.getByText("Clear filters"));
    expect(screen.getByText(/x265-FLUX/)).toBeTruthy();
  });

  it("lists unrecognised releases on request, under the same filter, and grabs one", async () => {
    const onGrab = vi.fn().mockResolvedValue(undefined);
    render(<ReleaseSearchModal title="Film" fetchReleases={() => Promise.resolve(list)} onGrab={onGrab} onClose={vi.fn()} />);
    expect(await screen.findByText("Show 2 releases not recognised as this title")).toBeTruthy();
    fireEvent.change(screen.getByLabelText("Filter these results"), { target: { value: "flux" } });
    fireEvent.click(screen.getByText("Show 1 matching release not recognised as this title"));
    expect(screen.getByText("Not recognised as Film")).toBeTruthy();
    const grabs = screen.getAllByRole("button", { name: "Grab" });
    fireEvent.click(grabs[grabs.length - 1]);
    await screen.findByText("Grabbed ✓");
    expect(onGrab).toHaveBeenCalledWith(expect.objectContaining({ title: "Filme.2021.1080p.WEB-DL.x265-FLUX" }));
  });

  it("searches by typed words and goes back", async () => {
    const fetchReleases = vi.fn().mockResolvedValue(list);
    render(<ReleaseSearchModal title="Film" typedSearch fetchReleases={fetchReleases} onGrab={vi.fn()} onClose={vi.fn()} />);
    await screen.findByLabelText("Filter these results");
    fireEvent.click(screen.getByText("Search with your own words"));
    fireEvent.change(screen.getByLabelText("Search the indexers for"), { target: { value: " Film FLUX " } });
    fireEvent.click(screen.getByRole("button", { name: "Search" }));
    await screen.findByLabelText("Filter these results");
    expect(fetchReleases).toHaveBeenLastCalledWith("Film FLUX");
    fireEvent.click(screen.getByText("Back to the usual search"));
    await screen.findByLabelText("Filter these results");
    expect(fetchReleases).toHaveBeenLastCalledWith(undefined);
  });
});
