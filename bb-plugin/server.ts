import type { BbPluginApi } from "@get-bb/plugin-sdk";

const NATIVE_SKILL_ROOTS = {
  user: [".harness/skills", ".agents/skills"],
  project: [".harness/skills", ".agents/skills", ".claude/skills"],
};

export default function plugin(bb: BbPluginApi): void {
  bb.providers.register({
    id: "acp-unreal-agent",
    displayName: "Unreal Agent",
    icon: "./icons/unreal-labs.svg",
    family: "acp",
    strings: {
      signInHint: "Sign in to Unreal Agent on the machine, then reload.",
      expiredHint:
        "Your Unreal Agent session expired. Sign in on the machine, then reload.",
      installUrl: "https://github.com/0x7067/unreal-agent",
      iconTint: { light: "#111827", dark: "#F5F5F5" },
    },
    experimental_visibility: "always",
    experimental_nativeSkillRoots: NATIVE_SKILL_ROOTS,
    experimental_bridgeOptions: {
      acpLaunchSpec: {
        displayName: "Unreal Agent",
        command: "unreal-agent-runner",
        args: ["acp"],
        env: {},
        nativeSkillRoots: NATIVE_SKILL_ROOTS,
      },
    },
    models: { scope: "host" },
    maintenance: { health: true, usage: false, installation: false },
    capabilities: {
      supportsServiceTier: true,
      supportsNativeUserQuestion: false,
      supportsManualCompaction: false,
      supportsThreadArchive: false,
      supportsThreadRename: false,
      fork: "none",
      permissionModes: ["accept-edits", "full"],
      reasoningLevels: ["low", "medium", "high", "xhigh", "max"],
    },
    reasoningLevels: [
      { id: "low", label: "Low" },
      { id: "medium", label: "Medium" },
      { id: "high", label: "High" },
      { id: "xhigh", label: "Extra High" },
      { id: "max", label: "Max" },
    ],
    serviceTiers: [
      { id: "default", label: "Default" },
      { id: "fast", label: "Fast" },
    ],
    composerActions: [],
  });
}
