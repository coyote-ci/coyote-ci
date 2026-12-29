import { useEffect, useRef, useState, type ReactNode } from "react";
import { PageHeader } from "../components/PageHeader";

const steps = [
  "Welcome",
  "Storage",
  "Identity provider",
  "Administrator",
  "Review",
];

export function SetupLayout({
  step,
  title,
  description,
  children,
}: {
  step?: number;
  title: string;
  description: string;
  children: ReactNode;
}) {
  const heading = useRef<HTMLDivElement>(null);
  useEffect(() => heading.current?.focus(), [title]);

  return (
    <div className="installation-shell">
      <header className="installation-brand">
        <img
          src="/coyote-wordmark.svg"
          width="106"
          height="25"
          alt="Coyote CI"
        />
        <span>Installation</span>
      </header>
      <main className="installation-main" aria-label="Coyote CI installation">
        {step !== undefined && (
          <aside
            className="installation-progress"
            aria-label="Installation progress"
          >
            <p className="installation-step-count">
              Step {step + 1} of {steps.length}
            </p>
            <ol>
              {steps.map((label, index) => (
                <li
                  key={label}
                  aria-current={index === step ? "step" : undefined}
                >
                  <span aria-hidden="true">
                    {index < step ? "\u2713" : index + 1}
                  </span>{" "}
                  {label}
                  {index < step && (
                    <span className="installation-sr-only"> (completed)</span>
                  )}
                </li>
              ))}
            </ol>
          </aside>
        )}
        <section className="installation-content">
          <div ref={heading} tabIndex={-1} aria-label={title}>
            <PageHeader title={title} description={description} />
          </div>
          {children}
        </section>
      </main>
    </div>
  );
}

export function SetupCopy({ value, label }: { value: string; label: string }) {
  const [result, setResult] = useState<{ value: string; message: string }>();

  async function copy() {
    setResult(undefined);
    try {
      await navigator.clipboard.writeText(value);
      setResult({ value, message: `${label} copied.` });
    } catch {
      setResult({
        value,
        message: `Could not copy ${label.toLowerCase()}. Select and copy the text manually.`,
      });
    }
  }

  return (
    <span className="installation-copy">
      <code>{value}</code>
      <button
        type="button"
        aria-label={`Copy ${label.toLowerCase()}`}
        onClick={() => void copy()}
      >
        Copy
      </button>
      <span role="status">{result?.value === value ? result.message : ""}</span>
    </span>
  );
}
