import { AccountingSettings } from "@/components/accounting-settings"
import { WorkspaceDomains } from "@/components/workspace-domains"
import { getSessionAccess, getSessionRole } from "@/lib/server-role"
import { redirect } from "next/navigation"
import { notFound } from "next/navigation"
import {
  CompanySettings,
  type CompanySettingsSection,
} from "@/components/company-settings"
export default async function SettingsSectionPage({
  params,
}: {
  params: Promise<{ section: string }>
}) {
  const { section } = await params
  if (section === "platform") {
    if (!(await getSessionAccess())?.platformAdmin) notFound()
    redirect("/admin")
  }
  if (
    ![
      "accounting",
      "domains",
      "company",
      "payments",
      "finance",
      "fields",
      "integrations",
      "activity",
      "statuses",
      "numbering",
    ].includes(section)
  )
    notFound()
  const role = await getSessionRole()
  if (section === "domains") {
    if (!role || !["owner", "developer"].includes(role))
      redirect("/settings/company")
    return <WorkspaceDomains />
  }
  if (section === "accounting") {
    if (!role || !["owner", "admin", "developer", "accountant"].includes(role))
      redirect("/profile")
    return <AccountingSettings />
  }
  if (!role || !["owner", "admin", "developer"].includes(role))
    redirect("/profile")
  if (
    ["payments", "integrations", "finance"].includes(section) &&
    role === "admin"
  )
    redirect("/settings/company")
  return <CompanySettings section={section as CompanySettingsSection} />
}
