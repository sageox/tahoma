import { openModal } from "./lib";
import { setNavigation } from "./nav";

// The dashboard's themes, by their data-theme in style.css, and the one saved in this browser.
export const themes: ReadonlyArray<[string, string]> = [
  ["system", "System"],
  ["light", "Tahoma light"],
  ["dark", "Tahoma dark"],
  ["solarized-light", "Solarized light"],
  ["latte", "Catppuccin Latte"],
  ["dawn", "Rosé Pine Dawn"],
  ["solarized-dark", "Solarized dark"],
  ["nord", "Nord"],
  ["dracula", "Dracula"],
  ["gruvbox", "Gruvbox"],
  ["tokyo-night", "Tokyo Night"],
  ["mocha", "Catppuccin Mocha"],
  ["contrast", "High contrast"],
];

// pickTheme shows each theme's sample, drawn in its colors, by a radio button; System's is half
// Tahoma light and half Tahoma dark. Choosing one, by a click or the arrow keys, applies it at
// once and saves it in this browser.
export function pickTheme(): void {
  setNavigation(false);
  const cur = document.documentElement.dataset.theme;
  const sample = (id: string) =>
    `<span class="sample" data-theme="${id}"><span><b>A<span>a</span></b>${["ok", "warn", "bad", "run"]
      .map((k) => `<i style="background:var(--${k})"></i>`)
      .join("")}</span></span>`;
  const m = openModal(
    `<div class="wide"><div class="row"><h1 id="theme-title" class="grow">Theme</h1><button onclick="this.closest('.modal').close()">Done</button></div>
    <div class="sub">Saved in this browser.</div>
    <div class="themes" role="radiogroup" aria-labelledby="theme-title">${themes
      .map(
        ([id, name]) => `<label>
      ${id === "system" ? sample("light") + sample("dark") : sample(id)}
      <input type="radio" name="theme" value="${id}"${id === cur ? " checked autofocus" : ""}>${name}</label>`
      )
      .join("")}</div></div>`,
    { labelBy: "theme-title" }
  );
  // Applied before it is saved: where a browser denies the dashboard storage, writing
  // localStorage throws, and the page still changes.
  m.onchange = (e) => {
    const target = e.target as HTMLInputElement | null;
    if (!target) return;
    document.documentElement.dataset.theme = target.value;
    try {
      localStorage.theme = target.value;
    } catch {
      // storage disabled
    }
  };
}
