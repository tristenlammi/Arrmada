// Scrim is the dim, click-to-close layer under a drawer that slides over the page (the
// sidebar on a narrow window). Unlike Modal it holds nothing: the drawer beside it owns
// focus and Escape, and the scrim only dims the page and closes on a click.
export function Scrim({ onClose, className, "aria-label": ariaLabel = "Close sidebar" }: { onClose: () => void; className?: string; "aria-label"?: string }) {
  const handleKeyDown = (e: React.KeyboardEvent) => {
    if (e.key === "Enter" || e.key === " ") {
      e.preventDefault(); // prevent page scroll on Space
      onClose();
    }
  };

  return (
    <div
      role="button"
      tabIndex={0}
      aria-label={ariaLabel}
      className={`fixed inset-0 bg-black/50 focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-accent ${className ?? ""}`}
      onClick={onClose}
      onKeyDown={handleKeyDown}
    />
  );
}
