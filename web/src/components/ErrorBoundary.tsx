import React from "react";

interface State {
  error: Error | null;
}

export class ErrorBoundary extends React.Component<
  { children: React.ReactNode },
  State
> {
  state: State = { error: null };

  static getDerivedStateFromError(error: Error): State {
    return { error };
  }

  render() {
    if (this.state.error) {
      return (
        <div className="scene-fallback" role="alert">
          <h2>Couldn&apos;t start the 3D studio</h2>
          <p style={{ maxWidth: 460, opacity: 0.8, margin: 0 }}>
            {this.state.error.message || "WebGL initialization failed in this browser."}
          </p>
          <a className="glass-pill glass-link" href="/">
            ← Return to Dashboard
          </a>
        </div>
      );
    }
    return this.props.children;
  }
}
