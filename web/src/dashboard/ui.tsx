import { Component, Suspense, useLayoutEffect, useRef, type ComponentProps, type ReactNode } from "react";
import { createPortal } from "react-dom";
import { state } from "./state";
import { errorMessage, logos } from "./lib";

// Keep a failed lazy import or render inside the view that requested it.
export class ViewBoundary extends Component<{ children: ReactNode }> {
  state = { message: "" };

  static getDerivedStateFromError(error: unknown) {
    return { message: errorMessage(error) || "Could not display this view." };
  }

  render() {
    return this.state.message
      ? <div className="empty" role="alert">{this.state.message}</div>
      : <Suspense fallback={null}>{this.props.children}</Suspense>;
  }
}

export function Icon({ name, className = "icon" }: { name: string; className?: string }) {
  return <svg className={className} aria-hidden="true" focusable="false"><use href={"/icons.svg#" + name} /></svg>;
}

export function Logo({ name, detail }: { name: string; detail?: string }) {
  const id = logos[name];
  if (!id) return name + (detail ? " · " + detail : "");
  return <>
    <svg className={"logo " + id} role="img"><title>{name}</title><use href={"/logos.svg#" + id} /></svg>
    {detail && " " + detail}
  </>;
}

export function Picture({ src }: { src?: string | null }) {
  return src ? <img className="pic" src={src} alt="" referrerPolicy="no-referrer" /> : null;
}

export function CoworkerSelect({ id, value, onChange }: {
  id: string;
  value: string;
  onChange: (coworker: string) => void;
}) {
  return <select id={id} aria-label="Coworker" value={value} onChange={e => onChange(e.target.value)}>
    <option value="">All coworkers</option>
    {state.coworkers.map(c => <option key={c.ID} value={c.ID}>{c.Name}</option>)}
  </select>;
}

// Keep the browser's focus trap, Escape handling and focus restoration.
export function Dialog({ className = "", ...props }: ComponentProps<"dialog">) {
  const ref = useRef<HTMLDialogElement>(null);
  useLayoutEffect(() => {
    const dialog = ref.current!;
    dialog.showModal();
    dialog.querySelector<HTMLElement>("[data-focus]")?.focus();
    return () => dialog.close();
  }, []);
  return createPortal(
    <dialog ref={ref} className={("modal " + className).trim()} {...props} />,
    document.body
  );
}
