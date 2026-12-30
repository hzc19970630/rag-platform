import { Button, Result } from "antd";
import { Component, type ErrorInfo, type ReactNode } from "react";
import { useTranslation } from "react-i18next";

type ErrorBoundaryProps = {
  children: ReactNode;
  resetKey?: string;
  onReload?: () => void;
};

type ErrorBoundaryState = {
  error: Error | null;
};

function ErrorFallback({ error, onReload, onReset }: { error: Error; onReload: () => void; onReset: () => void }) {
  const { t } = useTranslation();
  return (
    <div className="route-loading" role="alert">
      <Result
        status="error"
        title={t("common.unexpectedError")}
        subTitle={error.message || t("common.unexpectedErrorHint")}
        extra={[
          <Button key="reload" type="primary" onClick={onReload}>
            {t("common.reload")}
          </Button>,
          <Button key="retry" onClick={onReset}>
            {t("common.retry")}
          </Button>,
        ]}
      />
    </div>
  );
}

export class ErrorBoundary extends Component<ErrorBoundaryProps, ErrorBoundaryState> {
  state: ErrorBoundaryState = { error: null };

  static getDerivedStateFromError(error: Error): ErrorBoundaryState {
    return { error };
  }

  componentDidCatch(error: Error, errorInfo: ErrorInfo): void {
    console.error("Unhandled UI error:", error, errorInfo);
  }

  componentDidUpdate(prevProps: ErrorBoundaryProps): void {
    if (this.state.error && prevProps.resetKey !== this.props.resetKey) {
      this.setState({ error: null });
    }
  }

  private handleReload = () => {
    if (this.props.onReload) {
      this.props.onReload();
      return;
    }
    window.location.reload();
  };

  private handleReset = () => {
    this.setState({ error: null });
  };

  render(): ReactNode {
    if (this.state.error) {
      return (
        <ErrorFallback
          error={this.state.error}
          onReload={this.handleReload}
          onReset={this.handleReset}
        />
      );
    }
    return this.props.children;
  }
}
