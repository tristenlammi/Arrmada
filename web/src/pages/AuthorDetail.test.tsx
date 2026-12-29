// @vitest-environment jsdom
import { afterEach, expect, it, vi } from "vitest";
import { cleanup, fireEvent, render, screen } from "@testing-library/react";
import { MemoryRouter, Route, Routes } from "react-router-dom";
import { api } from "../lib/api";
import { bookAuthorApi, type LibraryAuthor } from "../lib/bookAuthorApi";
import { qualityApi } from "../lib/qualityApi";
import { AuthorDetail } from "./AuthorDetail";

afterEach(() => { cleanup(); vi.restoreAllMocks(); });

// #164: a catalogue that couldn't answer isn't an author with no more books.
it("says the author's books couldn't be loaded, and tries again", async () => {
  vi.spyOn(bookAuthorApi, "get").mockResolvedValue({ id: 3, name: "Ann Leckie", catalogue_key: "hc:a:9" } as LibraryAuthor);
  vi.spyOn(api, "books").mockResolvedValue({ books: [] } as unknown as Awaited<ReturnType<typeof api.books>>);
  vi.spyOn(api, "bookAuthorDetail").mockRejectedValue(new Error("limit"));
  vi.spyOn(qualityApi, "qualityProfiles").mockResolvedValue({ profiles: [] } as unknown as Awaited<ReturnType<typeof qualityApi.qualityProfiles>>);
  const works = vi.spyOn(api, "bookAuthorWorks").mockRejectedValueOnce(new Error("limit")).mockResolvedValue([]);
  render(<MemoryRouter initialEntries={["/books/authors/3"]}><Routes><Route path="/books/authors/:id" element={<AuthorDetail />} /></Routes></MemoryRouter>);
  expect(await screen.findByText(/Couldn't load this author's books from Hardcover right now/)).toBeTruthy();
  expect(screen.queryByText(/Couldn't find more books/)).toBeNull();
  fireEvent.click(screen.getByText("Try again"));
  expect(await screen.findByText(/Couldn't find more books/)).toBeTruthy();
  expect(works).toHaveBeenCalledTimes(2);
});
