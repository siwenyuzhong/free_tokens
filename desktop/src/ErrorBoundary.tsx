import { Component, type ErrorInfo, type ReactNode } from "react";
import { msg } from "./ui";

interface Props {
  children: ReactNode;
}

interface State {
  err: Error | null;
}

/** Catches render crashes so a broken page shows an error instead of a blank window. */
export class ErrorBoundary extends Component<Props, State> {
  state: State = { err: null };
  static getDerivedStateFromError(err: Error): State {
    return { err };
  }
  componentDidCatch(err: Error, info: ErrorInfo) {
    // Keep the console useful for the next debugging round.
    console.error("page crashed:", err, info.componentStack);
  }
  render() {
    if (this.state.err) {
      return (
        <div className="errorbox">
          <div style={{ fontWeight: 700, marginBottom: 6 }}>页面渲染出错</div>
          <div style={{ fontSize: 13 }}>{msg(this.state.err)}</div>
          <button className="btn small secondary" style={{ marginTop: 10 }} onClick={() => this.setState({ err: null })}>
            重试
          </button>
        </div>
      );
    }
    return this.props.children;
  }
}
