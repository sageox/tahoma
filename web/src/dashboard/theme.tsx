import { Dialog } from "./ui";

// The dashboard's themes, by their data-theme in style.css, and the one saved in this browser.
const themes: ReadonlyArray<[string, string]> = [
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

function Sample({ id }: { id: string }) {
  return <span className="sample" data-theme={id}><span><b>A<span>a</span></b>
    {["ok", "warn", "bad", "run"].map(k => <i key={k} style={{ background: `var(--${k})` }} />)}
  </span></span>;
}

export function Theme({ close }: { close: () => void }) {
  const current = document.documentElement.dataset.theme;
  function apply(id: string) {
    document.documentElement.dataset.theme = id;
    try {
      localStorage.theme = id;
    } catch {
      // The theme still applies when storage is disabled.
    }
  }
  return <Dialog aria-labelledby="theme-title" onClose={close}>
    <div className="wide">
      <div className="row"><h1 id="theme-title" className="grow">Theme</h1><button onClick={close}>Done</button></div>
      <div className="sub">Saved in this browser.</div>
      <div className="themes" role="radiogroup" aria-labelledby="theme-title">
        {themes.map(([id, name]) => <label key={id}>
          {id === "system" ? <><Sample id="light" /><Sample id="dark" /></> : <Sample id={id} />}
          <input type="radio" name="theme" value={id} defaultChecked={id === current}
            data-focus={id === current || undefined} onChange={() => apply(id)} />{name}
        </label>)}
      </div>
    </div>
  </Dialog>;
}
