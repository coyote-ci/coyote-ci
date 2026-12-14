import { canReadSystemAudit, useAuth } from "../auth-context";
import { AuditAccessDenied, AuditLog } from "../components/AuditLog";
import { PageHeader } from "../components/PageHeader";

export function SystemAuditLogPage() {
  const auth = useAuth();
  return (
    <>
      <PageHeader title="Audit Log" />
      {canReadSystemAudit(auth) ? (
        <AuditLog scope={{ audience: "system" }} />
      ) : (
        <AuditAccessDenied />
      )}
    </>
  );
}
