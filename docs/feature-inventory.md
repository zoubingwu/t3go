# T3 Code 0.1.13 后端功能明细

上游固定提交 `bc0f04da94f64b5e487c598761a43b4cf06b2ac9`。功能分组和验收口径见[兼容性总表](compatibility.md)。本表记录基线，入口存在仅按部分实现计。

| 范围 | 项数 |
|---|---:|
| WebSocket RPC | 261 |
| HTTP 与升级路由 | 85 |
| MCP 工具 | 95 |
| 公开线程命令 | 58 |
| 内部线程命令 | 17 |
| 线程领域事件 | 49 |
| 项目命令 | 3 |
| 项目领域事件 | 3 |
| 发布版 CLI | 80 |
| 内部 CLI | 19 |
| 模型驱动 | 11 |
| 源码托管驱动 | 8 |
| 数据库迁移 | 119 |
| 服务器运行模块 | 46 |
| 服务器设置 | 90 |
| 共享包与外部集成 | 31 |
| 外部 Relay 契约 | 32 |
| 官方用户功能指南 | 58 |

## WebSocket RPC

| 功能或入口 | 基线状态 | 说明 | 官方定义 |
|---|---|---|---|
| `server.upsertKeybinding` | 部分实现 | 请求 · AuthSettingsWriteScope | [rpc.ts L753](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/rpc.ts#L753) |
| `server.removeKeybinding` | 部分实现 | 请求 · AuthSettingsWriteScope | [rpc.ts L759](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/rpc.ts#L759) |
| `server.probe` | 部分实现 | 请求 · AuthOrchestrationReadScope | [rpc.ts L765](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/rpc.ts#L765) |
| `server.getConfig` | 部分实现 | 请求 · AuthOrchestrationReadScope | [rpc.ts L773](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/rpc.ts#L773) |
| `server.refreshProviders` | 待移植 | 请求 · AuthOrchestrationReadScope | [rpc.ts L779](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/rpc.ts#L779) |
| `server.getProviderRuntimeModeLimits` | 部分实现 | 请求 · AuthOrchestrationReadScope | [rpc.ts L818](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/rpc.ts#L818) |
| `server.updateProvider` | 待移植 | 请求 · AuthProvidersManageScope | [rpc.ts L827](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/rpc.ts#L827) |
| `provider.consumeResetCredit` | 待移植 | 请求 · AuthProvidersManageScope | [rpc.ts L835](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/rpc.ts#L835) |
| `provider.auth.start` | 待移植 | 请求 · AuthProvidersManageScope | [rpc.ts L841](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/rpc.ts#L841) |
| `provider.auth.respond` | 待移植 | 请求 · AuthProvidersManageScope | [rpc.ts L847](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/rpc.ts#L847) |
| `provider.auth.complete` | 待移植 | 请求 · AuthProvidersManageScope | [rpc.ts L853](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/rpc.ts#L853) |
| `provider.chatgpt.reconnect-profile` | 待移植 | 请求 · AuthProvidersManageScope | [rpc.ts L859](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/rpc.ts#L859) |
| `provider.chatgpt.import-profile` | 待移植 | 请求 · AuthProvidersManageScope | [rpc.ts L864](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/rpc.ts#L864) |
| `provider.chatgpt.handoff.subscribe` | 待移植 | 订阅 · AuthProvidersManageScope | [rpc.ts L869](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/rpc.ts#L869) |
| `provider.auth.cancel` | 待移植 | 请求 · AuthProvidersManageScope | [rpc.ts L876](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/rpc.ts#L876) |
| `provider.auth.removeMethod` | 待移植 | 请求 · AuthProvidersManageScope | [rpc.ts L882](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/rpc.ts#L882) |
| `provider.auth.logout` | 待移植 | 请求 · AuthProvidersManageScope | [rpc.ts L888](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/rpc.ts#L888) |
| `provider.auth.subscribe` | 待移植 | 订阅 · AuthProvidersManageScope | [rpc.ts L894](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/rpc.ts#L894) |
| `provider.install.start` | 待移植 | 请求 · AuthProvidersManageScope | [rpc.ts L901](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/rpc.ts#L901) |
| `provider.install.cancel` | 待移植 | 请求 · AuthProvidersManageScope | [rpc.ts L907](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/rpc.ts#L907) |
| `provider.install.subscribe` | 待移植 | 订阅 · AuthOrchestrationReadScope | [rpc.ts L913](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/rpc.ts#L913) |
| `provider.install.remove` | 待移植 | 请求 · AuthProvidersManageScope | [rpc.ts L920](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/rpc.ts#L920) |
| `server.getNpmRelease` | 待移植 | 请求 · AuthOrchestrationReadScope | [rpc.ts L926](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/rpc.ts#L926) |
| `server.updateServer` | 待移植 | 请求 · AuthEnvironmentMaintainScope | [rpc.ts L932](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/rpc.ts#L932) |
| `server.updateServerWithProgress` | 待移植 | 订阅 · AuthEnvironmentMaintainScope | [rpc.ts L938](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/rpc.ts#L938) |
| `server.commitDesktopUpdate` | 待移植 | 请求 · AuthEnvironmentMaintainScope | [rpc.ts L945](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/rpc.ts#L945) |
| `server.runStorageCleanup` | 待移植 | 请求 · AuthSettingsWriteScope | [rpc.ts L951](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/rpc.ts#L951) |
| `server.getStorageCleanupReport` | 待移植 | 订阅 · AuthOrchestrationReadScope | [rpc.ts L956](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/rpc.ts#L956) |
| `server.getDatabaseStorage` | 部分实现 | 订阅 · AuthOrchestrationReadScope | [rpc.ts L963](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/rpc.ts#L963) |
| `server.reclaimDatabaseSpace` | 部分实现 | 请求 · AuthEnvironmentMaintainScope | [rpc.ts L970](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/rpc.ts#L970) |
| `peerLinks.list` | 待移植 | 请求 · AuthAccessReadScope | [rpc.ts L975](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/rpc.ts#L975) |
| `peerLinks.names` | 待移植 | 请求 · AuthOrchestrationReadScope | [rpc.ts L982](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/rpc.ts#L982) |
| `peerLinks.link` | 待移植 | 请求 · AuthAccessWriteScope | [rpc.ts L988](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/rpc.ts#L988) |
| `peerLinks.unlink` | 待移植 | 请求 · AuthAccessWriteScope | [rpc.ts L994](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/rpc.ts#L994) |
| `peerLinks.subscribeThread` | 待移植 | 订阅 · AuthOrchestrationReadScope | [rpc.ts L1001](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/rpc.ts#L1001) |
| `peerLinks.threadHistoryPage` | 待移植 | 请求 · AuthOrchestrationReadScope | [rpc.ts L1008](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/rpc.ts#L1008) |
| `peerLinks.threadItem` | 待移植 | 请求 · AuthOrchestrationReadScope | [rpc.ts L1014](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/rpc.ts#L1014) |
| `peerLinks.pairClient` | 待移植 | 请求 · AuthAccessWriteScope | [rpc.ts L1020](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/rpc.ts#L1020) |
| `peerLinks.pairLink` | 待移植 | 请求 · 按请求内容鉴权 | [rpc.ts L1026](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/rpc.ts#L1026) |
| `peerLinks.answerRequest` | 待移植 | 请求 · AuthAccessWriteScope | [rpc.ts L1032](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/rpc.ts#L1032) |
| `server.getSettings` | 部分实现 | 请求 · AuthOrchestrationReadScope | [rpc.ts L1038](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/rpc.ts#L1038) |
| `server.updateSettings` | 部分实现 | 请求 · 按请求内容鉴权 | [rpc.ts L1044](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/rpc.ts#L1044) |
| `server.discoverSourceControl` | 部分实现 | 请求 · AuthOrchestrationReadScope | [rpc.ts L1053](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/rpc.ts#L1053) |
| `server.checkSecretSource` | 待移植 | 请求 · AuthSettingsWriteScope | [rpc.ts L1059](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/rpc.ts#L1059) |
| `server.searchAcpRegistry` | 待移植 | 请求 · AuthOrchestrationReadScope | [rpc.ts L1065](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/rpc.ts#L1065) |
| `server.prepareAcpRegistryAgent` | 待移植 | 请求 · AuthProvidersManageScope | [rpc.ts L1071](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/rpc.ts#L1071) |
| `server.uninstallAcpRegistryManagedBinary` | 待移植 | 请求 · AuthProvidersManageScope | [rpc.ts L1077](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/rpc.ts#L1077) |
| `server.acceptAcpRegistryUrlAuth` | 待移植 | 请求 · AuthProvidersManageScope | [rpc.ts L1086](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/rpc.ts#L1086) |
| `server.listAcpRegistrySessions` | 待移植 | 请求 · AuthOrchestrationReadScope | [rpc.ts L1092](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/rpc.ts#L1092) |
| `server.importAcpRegistrySession` | 待移植 | 请求 · AuthOrchestrationOperateScope | [rpc.ts L1098](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/rpc.ts#L1098) |
| `server.deleteAcpRegistrySession` | 待移植 | 请求 · AuthOrchestrationOperateScope | [rpc.ts L1104](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/rpc.ts#L1104) |
| `server.listAcpRegistryProviders` | 待移植 | 请求 · AuthOrchestrationReadScope | [rpc.ts L1110](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/rpc.ts#L1110) |
| `server.setAcpRegistryProvider` | 待移植 | 请求 · AuthProvidersManageScope | [rpc.ts L1116](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/rpc.ts#L1116) |
| `server.disableAcpRegistryProvider` | 待移植 | 请求 · AuthProvidersManageScope | [rpc.ts L1122](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/rpc.ts#L1122) |
| `server.logoutAcpRegistry` | 待移植 | 请求 · AuthProvidersManageScope | [rpc.ts L1131](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/rpc.ts#L1131) |
| `server.getTraceDiagnostics` | 部分实现 | 请求 · AuthDiagnosticsReadScope | [rpc.ts L1137](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/rpc.ts#L1137) |
| `server.getProcessDiagnostics` | 待移植 | 请求 · AuthDiagnosticsReadScope | [rpc.ts L1143](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/rpc.ts#L1143) |
| `server.getHostResources` | 待移植 | 请求 · AuthOrchestrationReadScope | [rpc.ts L1149](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/rpc.ts#L1149) |
| `server.getProcessResourceHistory` | 待移植 | 请求 · AuthDiagnosticsReadScope | [rpc.ts L1155](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/rpc.ts#L1155) |
| `server.getResourceTelemetryHistory` | 待移植 | 请求 · AuthDiagnosticsReadScope | [rpc.ts L1161](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/rpc.ts#L1161) |
| `server.retryResourceTelemetry` | 待移植 | 请求 · 按请求内容鉴权 | [rpc.ts L1170](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/rpc.ts#L1170) |
| `server.checkOtlpEndpoint` | 待移植 | 请求 · AuthSettingsWriteScope | [rpc.ts L1176](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/rpc.ts#L1176) |
| `server.listTextGeneratorModels` | 待移植 | 请求 · 按请求内容鉴权 | [rpc.ts L1182](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/rpc.ts#L1182) |
| `server.prepareTriage` | 待移植 | 请求 · AuthOrchestrationOperateScope | [rpc.ts L1188](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/rpc.ts#L1188) |
| `server.getUsageSummary` | 待移植 | 请求 · AuthDiagnosticsReadScope | [rpc.ts L1194](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/rpc.ts#L1194) |
| `server.refreshUsageRates` | 待移植 | 请求 · AuthDiagnosticsReadScope | [rpc.ts L1200](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/rpc.ts#L1200) |
| `server.signalProcess` | 待移植 | 请求 · AuthEnvironmentMaintainScope | [rpc.ts L1206](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/rpc.ts#L1206) |
| `cloud.getRelayClientStatus` | 待移植 | 请求 · AuthRelayReadScope | [rpc.ts L1212](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/rpc.ts#L1212) |
| `cloud.installRelayClient` | 待移植 | 订阅 · AuthRelayWriteScope | [rpc.ts L1218](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/rpc.ts#L1218) |
| `server.reportClientActivity` | 部分实现 | 请求 · AuthOrchestrationReadScope | [rpc.ts L1225](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/rpc.ts#L1225) |
| `pullRequests.list` | 待移植 | 请求 · AuthOrchestrationReadScope | [rpc.ts L1236](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/rpc.ts#L1236) |
| `pullRequests.listStats` | 待移植 | 请求 · AuthOrchestrationReadScope | [rpc.ts L1243](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/rpc.ts#L1243) |
| `pullRequests.filterOptions` | 待移植 | 请求 · AuthOrchestrationReadScope | [rpc.ts L1249](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/rpc.ts#L1249) |
| `pullRequests.routing` | 部分实现 | 请求 · AuthOrchestrationReadScope | [rpc.ts L1255](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/rpc.ts#L1255) |
| `pullRequests.routingIdentity` | 部分实现 | 请求 · AuthOrchestrationReadScope | [rpc.ts L1261](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/rpc.ts#L1261) |
| `pullRequests.summary` | 部分实现 | 请求 · AuthOrchestrationReadScope | [rpc.ts L1267](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/rpc.ts#L1267) |
| `pullRequests.stack` | 部分实现 | 请求 · AuthOrchestrationReadScope | [rpc.ts L1273](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/rpc.ts#L1273) |
| `pullRequests.linkedThreads` | 部分实现 | 请求 · AuthOrchestrationReadScope | [rpc.ts L1279](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/rpc.ts#L1279) |
| `pullRequests.detail` | 待移植 | 请求 · AuthOrchestrationReadScope | [rpc.ts L1285](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/rpc.ts#L1285) |
| `pullRequests.preview` | 待移植 | 请求 · AuthOrchestrationReadScope | [rpc.ts L1291](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/rpc.ts#L1291) |
| `pullRequests.checks` | 待移植 | 请求 · AuthOrchestrationReadScope | [rpc.ts L1297](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/rpc.ts#L1297) |
| `pullRequests.activity` | 待移植 | 请求 · AuthOrchestrationReadScope | [rpc.ts L1303](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/rpc.ts#L1303) |
| `pullRequests.reviewGuide` | 待移植 | 请求 · AuthOrchestrationReadScope | [rpc.ts L1309](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/rpc.ts#L1309) |
| `pullRequests.generateReviewGuide` | 待移植 | 请求 · AuthOrchestrationOperateScope | [rpc.ts L1315](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/rpc.ts#L1315) |
| `pullRequests.threadComments` | 待移植 | 请求 · AuthOrchestrationReadScope | [rpc.ts L1321](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/rpc.ts#L1321) |
| `pullRequests.diffFileContents` | 待移植 | 请求 · AuthOrchestrationReadScope | [rpc.ts L1327](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/rpc.ts#L1327) |
| `pullRequests.filesViewed` | 待移植 | 请求 · AuthOrchestrationReadScope | [rpc.ts L1333](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/rpc.ts#L1333) |
| `pullRequests.changeBreakdown` | 待移植 | 请求 · AuthOrchestrationReadScope | [rpc.ts L1339](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/rpc.ts#L1339) |
| `pullRequests.setFilesViewed` | 待移植 | 请求 · AuthSourceControlWriteScope | [rpc.ts L1345](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/rpc.ts#L1345) |
| `pullRequests.runAction` | 部分实现 | 请求 · AuthSourceControlWriteScope | [rpc.ts L1351](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/rpc.ts#L1351) |
| `pullRequests.update` | 部分实现 | 请求 · AuthSourceControlWriteScope | [rpc.ts L1358](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/rpc.ts#L1358) |
| `pullRequests.comment` | 部分实现 | 请求 · AuthSourceControlWriteScope | [rpc.ts L1364](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/rpc.ts#L1364) |
| `pullRequests.updateComment` | 部分实现 | 请求 · AuthSourceControlWriteScope | [rpc.ts L1370](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/rpc.ts#L1370) |
| `pullRequests.submitReview` | 部分实现 | 请求 · AuthSourceControlWriteScope | [rpc.ts L1376](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/rpc.ts#L1376) |
| `pullRequests.replyToThread` | 部分实现 | 请求 · AuthSourceControlWriteScope | [rpc.ts L1382](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/rpc.ts#L1382) |
| `pullRequests.setThreadResolution` | 部分实现 | 请求 · AuthSourceControlWriteScope | [rpc.ts L1388](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/rpc.ts#L1388) |
| `pullRequests.setReaction` | 部分实现 | 请求 · AuthSourceControlWriteScope | [rpc.ts L1394](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/rpc.ts#L1394) |
| `pullRequests.invalidate` | 部分实现 | 请求 · AuthOrchestrationReadScope | [rpc.ts L1400](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/rpc.ts#L1400) |
| `pullRequests.reportState` | 部分实现 | 请求 · AuthOrchestrationReadScope | [rpc.ts L1406](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/rpc.ts#L1406) |
| `pullRequests.subscribeRefreshes` | 部分实现 | 订阅 · AuthOrchestrationReadScope | [rpc.ts L1412](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/rpc.ts#L1412) |
| `pullRequests.subscribeLinkedThreadRefreshes` | 部分实现 | 订阅 · AuthOrchestrationReadScope | [rpc.ts L1420](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/rpc.ts#L1420) |
| `pullRequests.reviewerCandidates` | 待移植 | 请求 · AuthOrchestrationReadScope | [rpc.ts L1431](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/rpc.ts#L1431) |
| `pullRequests.requestReviewers` | 待移植 | 请求 · AuthSourceControlWriteScope | [rpc.ts L1437](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/rpc.ts#L1437) |
| `pullRequests.labelCandidates` | 待移植 | 请求 · AuthOrchestrationReadScope | [rpc.ts L1443](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/rpc.ts#L1443) |
| `pullRequests.setLabels` | 待移植 | 请求 · AuthSourceControlWriteScope | [rpc.ts L1449](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/rpc.ts#L1449) |
| `issues.list` | 待移植 | 请求 · AuthOrchestrationReadScope | [rpc.ts L1461](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/rpc.ts#L1461) |
| `issues.detail` | 待移植 | 请求 · AuthOrchestrationReadScope | [rpc.ts L1467](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/rpc.ts#L1467) |
| `issues.linkedThreads` | 部分实现 | 请求 · AuthOrchestrationReadScope | [rpc.ts L1474](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/rpc.ts#L1474) |
| `issues.comments` | 待移植 | 请求 · AuthOrchestrationReadScope | [rpc.ts L1480](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/rpc.ts#L1480) |
| `issues.templates` | 待移植 | 请求 · AuthOrchestrationReadScope | [rpc.ts L1486](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/rpc.ts#L1486) |
| `issues.candidates` | 待移植 | 请求 · AuthOrchestrationReadScope | [rpc.ts L1493](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/rpc.ts#L1493) |
| `issues.create` | 待移植 | 请求 · AuthSourceControlWriteScope | [rpc.ts L1499](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/rpc.ts#L1499) |
| `issues.comment` | 待移植 | 请求 · AuthSourceControlWriteScope | [rpc.ts L1505](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/rpc.ts#L1505) |
| `issues.update` | 待移植 | 请求 · AuthSourceControlWriteScope | [rpc.ts L1511](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/rpc.ts#L1511) |
| `issues.setState` | 待移植 | 请求 · AuthSourceControlWriteScope | [rpc.ts L1517](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/rpc.ts#L1517) |
| `issues.react` | 待移植 | 请求 · AuthSourceControlWriteScope | [rpc.ts L1523](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/rpc.ts#L1523) |
| `issueTrackers.list` | 待移植 | 请求 · AuthOrchestrationReadScope | [rpc.ts L1535](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/rpc.ts#L1535) |
| `issueTrackers.connect` | 待移植 | 请求 · AuthSettingsWriteScope | [rpc.ts L1545](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/rpc.ts#L1545) |
| `issueTrackers.bindProject` | 待移植 | 请求 · AuthSettingsWriteScope | [rpc.ts L1551](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/rpc.ts#L1551) |
| `sourceControl.lookupRepository` | 部分实现 | 请求 · AuthOrchestrationReadScope | [rpc.ts L1557](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/rpc.ts#L1557) |
| `sourceControl.cloneRepository` | 部分实现 | 请求 · AuthSourceControlWriteScope | [rpc.ts L1563](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/rpc.ts#L1563) |
| `sourceControl.signInStart` | 部分实现 | 请求 · AuthSettingsWriteScope | [rpc.ts L1570](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/rpc.ts#L1570) |
| `sourceControl.signInWait` | 部分实现 | 请求 · AuthSettingsWriteScope | [rpc.ts L1577](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/rpc.ts#L1577) |
| `sourceControl.signInCancel` | 部分实现 | 请求 · AuthSettingsWriteScope | [rpc.ts L1584](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/rpc.ts#L1584) |
| `sourceControl.appAccess` | 部分实现 | 请求 · AuthOrchestrationReadScope | [rpc.ts L1590](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/rpc.ts#L1590) |
| `sourceControl.starred` | 部分实现 | 请求 · AuthOrchestrationReadScope | [rpc.ts L1597](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/rpc.ts#L1597) |
| `sourceControl.star` | 部分实现 | 请求 · AuthSourceControlWriteScope | [rpc.ts L1604](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/rpc.ts#L1604) |
| `projectClone.start` | 部分实现 | 请求 · AuthSourceControlWriteScope | [rpc.ts L1611](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/rpc.ts#L1611) |
| `projectClone.cancel` | 部分实现 | 请求 · AuthSourceControlWriteScope | [rpc.ts L1621](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/rpc.ts#L1621) |
| `projectClone.retry` | 部分实现 | 请求 · AuthSourceControlWriteScope | [rpc.ts L1627](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/rpc.ts#L1627) |
| `subscribeProjectClones` | 部分实现 | 订阅 · AuthOrchestrationReadScope | [rpc.ts L1633](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/rpc.ts#L1633) |
| `sourceControl.publishRepository` | 待移植 | 请求 · AuthSourceControlWriteScope | [rpc.ts L1640](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/rpc.ts#L1640) |
| `projects.searchEntries` | 部分实现 | 请求 · AuthFilesystemReadScope | [rpc.ts L1646](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/rpc.ts#L1646) |
| `projects.searchContents` | 部分实现 | 请求 · AuthFilesystemReadScope | [rpc.ts L1652](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/rpc.ts#L1652) |
| `projects.listEntries` | 部分实现 | 请求 · AuthFilesystemReadScope | [rpc.ts L1658](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/rpc.ts#L1658) |
| `projects.listIgnoredFiles` | 部分实现 | 请求 · AuthFilesystemReadScope | [rpc.ts L1664](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/rpc.ts#L1664) |
| `projects.readFile` | 部分实现 | 请求 · AuthFilesystemReadScope | [rpc.ts L1670](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/rpc.ts#L1670) |
| `projects.writeFile` | 部分实现 | 请求 · AuthFilesystemWriteScope | [rpc.ts L1676](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/rpc.ts#L1676) |
| `projects.mutate` | 部分实现 | 请求 · 按请求内容鉴权 | [rpc.ts L1682](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/rpc.ts#L1682) |
| `projects.ensureScratch` | 部分实现 | 请求 · AuthOrchestrationOperateScope | [rpc.ts L1688](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/rpc.ts#L1688) |
| `projects.createNew` | 部分实现 | 请求 · AuthOrchestrationOperateScope | [rpc.ts L1694](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/rpc.ts#L1694) |
| `projects.createFromThread` | 部分实现 | 请求 · AuthOrchestrationOperateScope | [rpc.ts L1700](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/rpc.ts#L1700) |
| `shell.openInEditor` | 待移植 | 请求 · AuthOrchestrationOperateScope | [rpc.ts L1706](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/rpc.ts#L1706) |
| `filesystem.getMetadata` | 部分实现 | 请求 · AuthFilesystemReadScope | [rpc.ts L1711](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/rpc.ts#L1711) |
| `filesystem.browse` | 部分实现 | 请求 · AuthFilesystemReadScope | [rpc.ts L1717](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/rpc.ts#L1717) |
| `workspace.listFolders` | 部分实现 | 请求 · AuthFilesystemReadScope | [rpc.ts L1723](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/rpc.ts#L1723) |
| `workspace.scanFolders` | 部分实现 | 请求 · AuthFilesystemReadScope | [rpc.ts L1729](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/rpc.ts#L1729) |
| `workspace.taskFolder` | 部分实现 | 请求 · AuthFilesystemReadScope | [rpc.ts L1735](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/rpc.ts#L1735) |
| `workspace.addTaskFolderRepository` | 部分实现 | 请求 · AuthSourceControlWriteScope | [rpc.ts L1741](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/rpc.ts#L1741) |
| `workspace.layoutCommands` | 部分实现 | 请求 · AuthFilesystemReadScope | [rpc.ts L1750](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/rpc.ts#L1750) |
| `workspace.approveLayoutCommands` | 部分实现 | 请求 · AuthTerminalOperateScope | [rpc.ts L1756](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/rpc.ts#L1756) |
| `agentSessions.scan` | 待移植 | 请求 · AuthOrchestrationReadScope | [rpc.ts L1762](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/rpc.ts#L1762) |
| `agentSessions.import` | 待移植 | 请求 · AuthOrchestrationOperateScope | [rpc.ts L1768](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/rpc.ts#L1768) |
| `assets.createUrl` | 部分实现 | 请求 · 按请求内容鉴权 | [rpc.ts L1779](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/rpc.ts#L1779) |
| `assets.persistChatAttachments` | 部分实现 | 请求 · AuthOrchestrationOperateScope | [rpc.ts L1785](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/rpc.ts#L1785) |
| `attachments.createUploadUrl` | 部分实现 | 请求 · AuthOrchestrationOperateScope | [rpc.ts L1791](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/rpc.ts#L1791) |
| `attachments.delete` | 部分实现 | 请求 · AuthOrchestrationOperateScope | [rpc.ts L1797](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/rpc.ts#L1797) |
| `mcpApps.callTool` | 待移植 | 请求 · AuthOrchestrationOperateScope | [rpc.ts L1802](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/rpc.ts#L1802) |
| `mcpApps.toolInfo` | 待移植 | 请求 · AuthOrchestrationReadScope | [rpc.ts L1808](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/rpc.ts#L1808) |
| `mcpApps.updateModelContext` | 待移植 | 请求 · AuthOrchestrationOperateScope | [rpc.ts L1814](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/rpc.ts#L1814) |
| `mcpApps.readResource` | 待移植 | 请求 · AuthOrchestrationReadScope | [rpc.ts L1819](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/rpc.ts#L1819) |
| `provider.uploadFeedback` | 待移植 | 请求 · AuthOrchestrationOperateScope | [rpc.ts L1825](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/rpc.ts#L1825) |
| `provider.mcpSignIn.start` | 待移植 | 请求 · AuthProvidersManageScope | [rpc.ts L1831](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/rpc.ts#L1831) |
| `provider.mcpSignIn.complete` | 待移植 | 请求 · AuthProvidersManageScope | [rpc.ts L1837](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/rpc.ts#L1837) |
| `subscribeVcsBranch` | 部分实现 | 订阅 · AuthOrchestrationReadScope | [rpc.ts L1843](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/rpc.ts#L1843) |
| `vcs.refreshBranch` | 部分实现 | 请求 · AuthOrchestrationReadScope | [rpc.ts L1850](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/rpc.ts#L1850) |
| `subscribeVcsStatus` | 部分实现 | 订阅 · AuthOrchestrationReadScope | [rpc.ts L1856](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/rpc.ts#L1856) |
| `vcs.pull` | 部分实现 | 请求 · AuthSourceControlWriteScope | [rpc.ts L1863](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/rpc.ts#L1863) |
| `vcs.refreshStatus` | 部分实现 | 请求 · AuthOrchestrationReadScope | [rpc.ts L1869](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/rpc.ts#L1869) |
| `subscribeWorktreeSetup` | 待移植 | 订阅 · AuthOrchestrationReadScope | [rpc.ts L1878](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/rpc.ts#L1878) |
| `worktreeSetup.cancel` | 待移植 | 请求 · AuthOrchestrationOperateScope | [rpc.ts L1885](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/rpc.ts#L1885) |
| `git.runStackedAction` | 待移植 | 订阅 · 按请求内容鉴权 | [rpc.ts L1891](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/rpc.ts#L1891) |
| `git.resolvePullRequest` | 部分实现 | 请求 · AuthOrchestrationReadScope | [rpc.ts L1898](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/rpc.ts#L1898) |
| `git.preparePullRequestThread` | 部分实现 | 请求 · 按请求内容鉴权 | [rpc.ts L1904](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/rpc.ts#L1904) |
| `vcs.listRefs` | 部分实现 | 请求 · AuthOrchestrationReadScope | [rpc.ts L1910](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/rpc.ts#L1910) |
| `vcs.createWorktree` | 部分实现 | 请求 · AuthSourceControlWriteScope | [rpc.ts L1916](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/rpc.ts#L1916) |
| `vcs.removeWorktree` | 部分实现 | 请求 · AuthSourceControlWriteScope | [rpc.ts L1923](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/rpc.ts#L1923) |
| `vcs.createRef` | 部分实现 | 请求 · AuthSourceControlWriteScope | [rpc.ts L1928](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/rpc.ts#L1928) |
| `vcs.switchRef` | 部分实现 | 请求 · AuthSourceControlWriteScope | [rpc.ts L1934](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/rpc.ts#L1934) |
| `vcs.init` | 部分实现 | 请求 · AuthSourceControlWriteScope | [rpc.ts L1940](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/rpc.ts#L1940) |
| `review.getBranchCommits` | 部分实现 | 请求 · AuthFilesystemReadScope | [rpc.ts L1945](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/rpc.ts#L1945) |
| `review.getDiffPreview` | 部分实现 | 请求 · AuthFilesystemReadScope | [rpc.ts L1951](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/rpc.ts#L1951) |
| `review.getDiffFileContents` | 部分实现 | 请求 · AuthFilesystemReadScope | [rpc.ts L1957](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/rpc.ts#L1957) |
| `terminal.open` | 部分实现 | 请求 · AuthTerminalOperateScope | [rpc.ts L1963](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/rpc.ts#L1963) |
| `terminal.attach` | 部分实现 | 订阅 · AuthTerminalOperateScope | [rpc.ts L1969](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/rpc.ts#L1969) |
| `terminal.observe` | 部分实现 | 订阅 · AuthTerminalReadScope | [rpc.ts L1976](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/rpc.ts#L1976) |
| `terminal.write` | 部分实现 | 请求 · AuthTerminalOperateScope | [rpc.ts L1983](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/rpc.ts#L1983) |
| `terminal.resize` | 部分实现 | 请求 · AuthTerminalOperateScope | [rpc.ts L1988](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/rpc.ts#L1988) |
| `terminal.clear` | 部分实现 | 请求 · AuthTerminalOperateScope | [rpc.ts L1993](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/rpc.ts#L1993) |
| `terminal.close` | 部分实现 | 请求 · AuthTerminalOperateScope | [rpc.ts L1998](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/rpc.ts#L1998) |
| `preview.open` | 待移植 | 请求 · AuthPreviewOperateScope | [rpc.ts L2003](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/rpc.ts#L2003) |
| `preview.resize` | 待移植 | 请求 · AuthPreviewOperateScope | [rpc.ts L2009](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/rpc.ts#L2009) |
| `preview.adjust` | 待移植 | 请求 · AuthPreviewOperateScope | [rpc.ts L2015](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/rpc.ts#L2015) |
| `preview.close` | 待移植 | 请求 · AuthPreviewOperateScope | [rpc.ts L2021](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/rpc.ts#L2021) |
| `preview.list` | 待移植 | 请求 · AuthOrchestrationReadScope | [rpc.ts L2026](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/rpc.ts#L2026) |
| `preview.clearProfile` | 待移植 | 请求 · AuthPreviewOperateScope | [rpc.ts L2032](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/rpc.ts#L2032) |
| `preview.reportProfiles` | 待移植 | 请求 · AuthPreviewOperateScope | [rpc.ts L2037](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/rpc.ts#L2037) |
| `preview.reportStatus` | 待移植 | 请求 · AuthPreviewOperateScope | [rpc.ts L2042](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/rpc.ts#L2042) |
| `subscribePreviewEvents` | 待移植 | 订阅 · AuthOrchestrationReadScope | [rpc.ts L2047](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/rpc.ts#L2047) |
| `preview.stopLocalServer` | 待移植 | 请求 · AuthTerminalOperateScope | [rpc.ts L2054](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/rpc.ts#L2054) |
| `subscribeDiscoveredLocalServers` | 待移植 | 订阅 · AuthOrchestrationReadScope | [rpc.ts L2059](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/rpc.ts#L2059) |
| `device.testHost` | 待移植 | 请求 · AuthSettingsWriteScope | [rpc.ts L2068](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/rpc.ts#L2068) |
| `device.easAccount` | 待移植 | 请求 · 按请求内容鉴权 | [rpc.ts L2074](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/rpc.ts#L2074) |
| `device.simlockIdentity` | 待移植 | 请求 · 按请求内容鉴权 | [rpc.ts L2080](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/rpc.ts#L2080) |
| `device.list` | 待移植 | 请求 · AuthOrchestrationReadScope | [rpc.ts L2086](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/rpc.ts#L2086) |
| `device.configure` | 待移植 | 请求 · AuthSettingsWriteScope | [rpc.ts L2092](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/rpc.ts#L2092) |
| `device.open` | 待移植 | 请求 · AuthOrchestrationOperateScope | [rpc.ts L2098](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/rpc.ts#L2098) |
| `device.close` | 待移植 | 请求 · AuthOrchestrationOperateScope | [rpc.ts L2104](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/rpc.ts#L2104) |
| `device.shutdown` | 待移植 | 请求 · AuthOrchestrationOperateScope | [rpc.ts L2109](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/rpc.ts#L2109) |
| `device.detail` | 待移植 | 请求 · AuthOrchestrationReadScope | [rpc.ts L2114](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/rpc.ts#L2114) |
| `device.action` | 待移植 | 请求 · AuthOrchestrationOperateScope | [rpc.ts L2120](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/rpc.ts#L2120) |
| `subscribeDeviceState` | 待移植 | 订阅 · AuthOrchestrationReadScope | [rpc.ts L2126](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/rpc.ts#L2126) |
| `orchestration.dispatchCommand` | 部分实现 | 请求 · 按请求内容鉴权 | [rpc.ts L2133](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/rpc.ts#L2133) |
| `orchestration.getTurnDiff` | 部分实现 | 请求 · AuthOrchestrationReadScope | [rpc.ts L2139](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/rpc.ts#L2139) |
| `orchestration.getFullThreadDiff` | 部分实现 | 请求 · AuthOrchestrationReadScope | [rpc.ts L2145](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/rpc.ts#L2145) |
| `orchestration.searchThread` | 部分实现 | 请求 · AuthOrchestrationReadScope | [rpc.ts L2154](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/rpc.ts#L2154) |
| `orchestration.searchThreadStream` | 部分实现 | 订阅 · AuthOrchestrationReadScope | [rpc.ts L2160](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/rpc.ts#L2160) |
| `orchestration.searchThreads` | 部分实现 | 请求 · AuthOrchestrationReadScope | [rpc.ts L2170](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/rpc.ts#L2170) |
| `orchestration.getArchivedShellSnapshot` | 部分实现 | 请求 · AuthOrchestrationReadScope | [rpc.ts L2176](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/rpc.ts#L2176) |
| `orchestration.getThreadFamily` | 待移植 | 请求 · AuthOrchestrationReadScope | [rpc.ts L2185](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/rpc.ts#L2185) |
| `orchestration.getThreadTitles` | 部分实现 | 请求 · AuthOrchestrationReadScope | [rpc.ts L2191](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/rpc.ts#L2191) |
| `orchestration.getThreadLinkMetadata` | 部分实现 | 请求 · AuthOrchestrationReadScope | [rpc.ts L2197](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/rpc.ts#L2197) |
| `orchestration.getWorktreeThreadIds` | 待移植 | 请求 · AuthOrchestrationReadScope | [rpc.ts L2206](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/rpc.ts#L2206) |
| `orchestration.getOlderSettledThreads` | 部分实现 | 请求 · AuthOrchestrationReadScope | [rpc.ts L2215](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/rpc.ts#L2215) |
| `orchestration.getThreadProjection` | 部分实现 | 请求 · AuthOrchestrationReadScope | [rpc.ts L2224](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/rpc.ts#L2224) |
| `orchestration.stopWorkflow` | 待移植 | 请求 · AuthOrchestrationOperateScope | [rpc.ts L2233](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/rpc.ts#L2233) |
| `orchestration.forceStopThread` | 待移植 | 请求 · AuthOrchestrationOperateScope | [rpc.ts L2239](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/rpc.ts#L2239) |
| `orchestration.getWorkflowScript` | 待移植 | 请求 · AuthOrchestrationReadScope | [rpc.ts L2245](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/rpc.ts#L2245) |
| `orchestration.getNativeChildWork` | 待移植 | 请求 · AuthOrchestrationReadScope | [rpc.ts L2254](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/rpc.ts#L2254) |
| `orchestration.getTurnItem` | 部分实现 | 请求 · AuthOrchestrationReadScope | [rpc.ts L2263](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/rpc.ts#L2263) |
| `orchestration.launchThread` | 部分实现 | 请求 · 按请求内容鉴权 | [rpc.ts L2269](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/rpc.ts#L2269) |
| `orchestration.subscribeShell` | 部分实现 | 订阅 · AuthOrchestrationReadScope | [rpc.ts L2275](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/rpc.ts#L2275) |
| `orchestration.subscribeThread` | 部分实现 | 订阅 · AuthOrchestrationReadScope | [rpc.ts L2282](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/rpc.ts#L2282) |
| `orchestration.subscribeCommandOutput` | 待移植 | 订阅 · AuthOrchestrationReadScope | [rpc.ts L2289](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/rpc.ts#L2289) |
| `orchestration.subscribePromptSuggestion` | 待移植 | 订阅 · AuthOrchestrationReadScope | [rpc.ts L2299](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/rpc.ts#L2299) |
| `subscribeTerminalMetadata` | 部分实现 | 订阅 · AuthTerminalReadScope | [rpc.ts L2309](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/rpc.ts#L2309) |
| `subscribeServerConfig` | 部分实现 | 订阅 · AuthOrchestrationReadScope | [rpc.ts L2316](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/rpc.ts#L2316) |
| `subscribeServerLifecycle` | 部分实现 | 订阅 · AuthOrchestrationReadScope | [rpc.ts L2340](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/rpc.ts#L2340) |
| `workflows.subscribe` | 待移植 | 订阅 · AuthOrchestrationReadScope | [rpc.ts L2347](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/rpc.ts#L2347) |
| `workflows.counts` | 待移植 | 订阅 · AuthOrchestrationReadScope | [rpc.ts L2354](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/rpc.ts#L2354) |
| `workflows.get` | 待移植 | 请求 · AuthOrchestrationReadScope | [rpc.ts L2361](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/rpc.ts#L2361) |
| `workflows.about` | 待移植 | 请求 · AuthOrchestrationReadScope | [rpc.ts L2367](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/rpc.ts#L2367) |
| `workflows.answer` | 待移植 | 请求 · AuthOrchestrationOperateScope | [rpc.ts L2373](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/rpc.ts#L2373) |
| `workflows.resume` | 待移植 | 请求 · AuthOrchestrationOperateScope | [rpc.ts L2378](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/rpc.ts#L2378) |
| `workflows.cancel` | 待移植 | 请求 · AuthOrchestrationOperateScope | [rpc.ts L2383](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/rpc.ts#L2383) |
| `workflows.getDefinition` | 待移植 | 请求 · AuthFilesystemReadScope | [rpc.ts L2388](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/rpc.ts#L2388) |
| `workflows.saveDefinition` | 待移植 | 请求 · AuthTerminalOperateScope | [rpc.ts L2394](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/rpc.ts#L2394) |
| `workflows.deleteDefinition` | 待移植 | 请求 · AuthTerminalOperateScope | [rpc.ts L2400](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/rpc.ts#L2400) |
| `scheduledTasks.subscribe` | 待移植 | 订阅 · AuthOrchestrationReadScope | [rpc.ts L2406](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/rpc.ts#L2406) |
| `scheduledTasks.upsert` | 待移植 | 请求 · AuthOrchestrationOperateScope | [rpc.ts L2413](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/rpc.ts#L2413) |
| `scheduledTasks.setEnabled` | 待移植 | 请求 · AuthOrchestrationOperateScope | [rpc.ts L2419](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/rpc.ts#L2419) |
| `scheduledTasks.delete` | 待移植 | 请求 · AuthOrchestrationOperateScope | [rpc.ts L2425](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/rpc.ts#L2425) |
| `scheduledTasks.runNow` | 待移植 | 请求 · AuthOrchestrationOperateScope | [rpc.ts L2431](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/rpc.ts#L2431) |
| `scheduledTasks.rotateWebhookToken` | 待移植 | 请求 · AuthOrchestrationOperateScope | [rpc.ts L2437](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/rpc.ts#L2437) |
| `guestShare.create` | 待移植 | 请求 · 按请求内容鉴权 | [rpc.ts L2446](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/rpc.ts#L2446) |
| `secrets.answerRequest` | 待移植 | 请求 · 按请求内容鉴权 | [rpc.ts L2452](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/rpc.ts#L2452) |
| `agentFeedback.answerRequest` | 待移植 | 请求 · AuthOrchestrationOperateScope | [rpc.ts L2457](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/rpc.ts#L2457) |
| `scheduledTasks.listWebhookDeliveries` | 待移植 | 请求 · AuthOrchestrationOperateScope | [rpc.ts L2462](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/rpc.ts#L2462) |
| `scheduledTasks.getWebhookDelivery` | 待移植 | 请求 · AuthOrchestrationOperateScope | [rpc.ts L2471](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/rpc.ts#L2471) |
| `subscribeAuthAccess` | 部分实现 | 订阅 · AuthAccessReadScope | [rpc.ts L2480](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/rpc.ts#L2480) |
| `subscribeResourceTelemetry` | 待移植 | 订阅 · AuthDiagnosticsReadScope | [rpc.ts L2487](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/rpc.ts#L2487) |

## HTTP 与升级路由

| 功能或入口 | 基线状态 | 说明 | 官方定义 |
|---|---|---|---|
| `* /api/device-hub/*` | 待移植 | 原始路由 | [DeviceHubProxy.ts L270](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/apps/server/src/device/DeviceHubProxy.ts#L270) |
| `GET *` | 部分实现 | 原始路由 | [http.ts L847](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/apps/server/src/http.ts#L847) |
| `GET /.well-known/oauth-authorization-server` | 部分实现 | EnvironmentHttpApi | [environmentHttp.ts L693](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/environmentHttp.ts#L693) |
| `GET /.well-known/oauth-protected-resource` | 部分实现 | EnvironmentHttpApi | [environmentHttp.ts L683](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/environmentHttp.ts#L683) |
| `GET /.well-known/oauth-protected-resource/mcp` | 部分实现 | EnvironmentHttpApi | [environmentHttp.ts L688](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/environmentHttp.ts#L688) |
| `GET /.well-known/t3/desktop-readiness` | 部分实现 | 原始路由 | [http.ts L408](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/apps/server/src/http.ts#L408) |
| `GET /.well-known/t3/environment` | 部分实现 | EnvironmentHttpApi | [environmentHttp.ts L590](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/environmentHttp.ts#L590) |
| `GET /api/assets/*` | 部分实现 | 原始路由 | [http.ts L516](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/apps/server/src/http.ts#L516) |
| `GET /api/auth/session` | 部分实现 | EnvironmentHttpApi | [environmentHttp.ts L597](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/environmentHttp.ts#L597) |
| `GET /api/connect/link-state` | 待移植 | EnvironmentHttpApi | [environmentHttp.ts L1014](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/environmentHttp.ts#L1014) |
| `GET /api/guest/attachment` | 待移植 | 原始路由 | [http.ts L307](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/apps/server/src/guest/http.ts#L307) |
| `GET /api/guest/command-output` | 待移植 | 原始路由 | [http.ts L291](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/apps/server/src/guest/http.ts#L291) |
| `GET /api/guest/history` | 待移植 | 原始路由 | [http.ts L269](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/apps/server/src/guest/http.ts#L269) |
| `GET /api/guest/item` | 待移植 | 原始路由 | [http.ts L250](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/apps/server/src/guest/http.ts#L250) |
| `GET /api/guest/media` | 待移植 | 原始路由 | [http.ts L337](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/apps/server/src/guest/http.ts#L337) |
| `GET /api/guest/render` | 待移植 | 原始路由 | [http.ts L232](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/apps/server/src/guest/http.ts#L232) |
| `GET /api/guest/session` | 待移植 | 原始路由 | [http.ts L216](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/apps/server/src/guest/http.ts#L216) |
| `GET /api/guest/stream` | 待移植 | 原始路由 | [http.ts L203](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/apps/server/src/guest/http.ts#L203) |
| `GET /api/hooks/:hookId/:token` | 待移植 | EnvironmentHttpApi | [environmentHttp.ts L1100](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/environmentHttp.ts#L1100) |
| `GET /api/links/thread/history` | 待移植 | 原始路由 | [linkThreadHttp.ts L121](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/apps/server/src/peer/linkThreadHttp.ts#L121) |
| `GET /api/links/thread/item` | 待移植 | 原始路由 | [linkThreadHttp.ts L141](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/apps/server/src/peer/linkThreadHttp.ts#L141) |
| `GET /api/links/thread/stream` | 待移植 | 原始路由 | [linkThreadHttp.ts L96](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/apps/server/src/peer/linkThreadHttp.ts#L96) |
| `GET /api/orchestration/shell` | 部分实现 | EnvironmentHttpApi | [environmentHttp.ts L775](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/environmentHttp.ts#L775) |
| `GET /api/orchestration/threads/:threadId` | 部分实现 | EnvironmentHttpApi | [environmentHttp.ts L783](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/environmentHttp.ts#L783) |
| `GET /api/orchestration/threads/:threadId/bounded` | 部分实现 | EnvironmentHttpApi | [environmentHttp.ts L799](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/environmentHttp.ts#L799) |
| `GET /api/orchestration/threads/:threadId/history` | 部分实现 | EnvironmentHttpApi | [environmentHttp.ts L808](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/environmentHttp.ts#L808) |
| `GET /api/orchestration/threads/:threadId/transcript` | 部分实现 | EnvironmentHttpApi | [environmentHttp.ts L791](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/environmentHttp.ts#L791) |
| `GET /api/preview-stream/*` | 待移植 | 原始路由 | [ServerBrowserStream.ts L311](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/apps/server/src/preview/ServerBrowserStream.ts#L311) |
| `GET /api/preview/tunnel` | 待移植 | 原始路由 | [PreviewTunnel.ts L217](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/apps/server/src/preview/PreviewTunnel.ts#L217) |
| `GET /api/projects` | 部分实现 | EnvironmentHttpApi | [environmentHttp.ts L819](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/environmentHttp.ts#L819) |
| `GET /api/voice/cloud/keys` | 待移植 | EnvironmentHttpApi | [environmentHttp.ts L856](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/environmentHttp.ts#L856) |
| `GET /api/voice/cloud/openrouter/models` | 待移植 | EnvironmentHttpApi | [environmentHttp.ts L877](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/environmentHttp.ts#L877) |
| `GET /api/voice/models` | 待移植 | EnvironmentHttpApi | [environmentHttp.ts L914](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/environmentHttp.ts#L914) |
| `GET /api/voice/status` | 待移植 | EnvironmentHttpApi | [environmentHttp.ts L900](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/environmentHttp.ts#L900) |
| `GET /callback` | 待移植 | CLI 临时回调 | [CliTokenManager.ts L517](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/apps/server/src/cloud/CliTokenManager.ts#L517) |
| `GET /oauth/mcp/authorize` | 部分实现 | EnvironmentHttpApi | [environmentHttp.ts L704](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/environmentHttp.ts#L704) |
| `GET /ws` | 部分实现 | 原始路由 | [ws.ts L3828](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/apps/server/src/ws.ts#L3828) |
| `GET /ws/voice` | 待移植 | 原始路由 | [stream.ts L121](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/apps/server/src/speech/stream.ts#L121) |
| `PATCH /api/hooks/:hookId/:token` | 待移植 | EnvironmentHttpApi | [environmentHttp.ts L1099](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/environmentHttp.ts#L1099) |
| `POST /api/attachments/upload/*` | 部分实现 | 原始路由 | [http.ts L575](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/apps/server/src/http.ts#L575) |
| `POST /api/auth/browser-session` | 部分实现 | EnvironmentHttpApi | [environmentHttp.ts L604](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/environmentHttp.ts#L604) |
| `POST /api/auth/clients/revoke` | 部分实现 | EnvironmentHttpApi | [environmentHttp.ts L650](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/environmentHttp.ts#L650) |
| `POST /api/auth/clients/revoke-others` | 部分实现 | EnvironmentHttpApi | [environmentHttp.ts L674](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/environmentHttp.ts#L674) |
| `POST /api/auth/connect-devices/approve` | 部分实现 | EnvironmentHttpApi | [environmentHttp.ts L658](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/environmentHttp.ts#L658) |
| `POST /api/auth/connect-devices/revoke` | 部分实现 | EnvironmentHttpApi | [environmentHttp.ts L666](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/environmentHttp.ts#L666) |
| `POST /api/auth/pairing-links/revoke` | 部分实现 | EnvironmentHttpApi | [environmentHttp.ts L642](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/environmentHttp.ts#L642) |
| `POST /api/auth/pairing-token` | 部分实现 | EnvironmentHttpApi | [environmentHttp.ts L634](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/environmentHttp.ts#L634) |
| `POST /api/auth/websocket-ticket` | 部分实现 | EnvironmentHttpApi | [environmentHttp.ts L619](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/environmentHttp.ts#L619) |
| `POST /api/auth/websocket-ticket/:use` | 部分实现 | EnvironmentHttpApi | [environmentHttp.ts L626](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/environmentHttp.ts#L626) |
| `POST /api/connect/link-proof` | 待移植 | EnvironmentHttpApi | [environmentHttp.ts L998](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/environmentHttp.ts#L998) |
| `POST /api/connect/live-activity-preference` | 待移植 | EnvironmentHttpApi | [environmentHttp.ts L1043](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/environmentHttp.ts#L1043) |
| `POST /api/connect/preferences` | 待移植 | EnvironmentHttpApi | [environmentHttp.ts L1035](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/environmentHttp.ts#L1035) |
| `POST /api/connect/reachability` | 待移植 | EnvironmentHttpApi | [environmentHttp.ts L1021](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/environmentHttp.ts#L1021) |
| `POST /api/connect/relay-config` | 待移植 | EnvironmentHttpApi | [environmentHttp.ts L1006](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/environmentHttp.ts#L1006) |
| `POST /api/connect/unlink` | 待移植 | EnvironmentHttpApi | [environmentHttp.ts L1028](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/environmentHttp.ts#L1028) |
| `POST /api/guest/messages` | 待移植 | 原始路由 | [http.ts L181](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/apps/server/src/guest/http.ts#L181) |
| `POST /api/guest/redeem` | 待移植 | 原始路由 | [http.ts L108](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/apps/server/src/guest/http.ts#L108) |
| `POST /api/hooks/:hookId/:token` | 待移植 | EnvironmentHttpApi | [environmentHttp.ts L1097](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/environmentHttp.ts#L1097) |
| `POST /api/observability/v1/traces` | 隐私例外 | 保留本地追踪，移除远程导出 | [http.ts L435](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/apps/server/src/http.ts#L435) |
| `POST /api/peer-link/client-pairing` | 待移植 | EnvironmentHttpApi | [environmentHttp.ts L1070](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/environmentHttp.ts#L1070) |
| `POST /api/preview-stream/upload` | 待移植 | 原始路由 | [ServerBrowserStream.ts L312](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/apps/server/src/preview/ServerBrowserStream.ts#L312) |
| `POST /api/projects/mutate` | 部分实现 | EnvironmentHttpApi | [environmentHttp.ts L826](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/environmentHttp.ts#L826) |
| `POST /api/pull-requests/diff` | 待移植 | EnvironmentHttpApi | [environmentHttp.ts L835](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/environmentHttp.ts#L835) |
| `POST /api/t3-connect/health` | 待移植 | EnvironmentHttpApi | [environmentHttp.ts L1051](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/environmentHttp.ts#L1051) |
| `POST /api/t3-connect/mint-credential` | 待移植 | EnvironmentHttpApi | [environmentHttp.ts L1058](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/environmentHttp.ts#L1058) |
| `POST /api/voice/acceleration` | 待移植 | EnvironmentHttpApi | [environmentHttp.ts L962](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/environmentHttp.ts#L962) |
| `POST /api/voice/cloud/:provider/key` | 待移植 | EnvironmentHttpApi | [environmentHttp.ts L863](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/environmentHttp.ts#L863) |
| `POST /api/voice/cloud/:provider/transcribe` | 待移植 | EnvironmentHttpApi | [environmentHttp.ts L884](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/environmentHttp.ts#L884) |
| `POST /api/voice/model-unload-timeout` | 待移植 | EnvironmentHttpApi | [environmentHttp.ts L970](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/environmentHttp.ts#L970) |
| `POST /api/voice/models/cancel` | 待移植 | EnvironmentHttpApi | [environmentHttp.ts L938](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/environmentHttp.ts#L938) |
| `POST /api/voice/models/download` | 待移植 | EnvironmentHttpApi | [environmentHttp.ts L922](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/environmentHttp.ts#L922) |
| `POST /api/voice/models/link` | 待移植 | EnvironmentHttpApi | [environmentHttp.ts L954](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/environmentHttp.ts#L954) |
| `POST /api/voice/models/prepare` | 待移植 | EnvironmentHttpApi | [environmentHttp.ts L907](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/environmentHttp.ts#L907) |
| `POST /api/voice/models/remove` | 待移植 | EnvironmentHttpApi | [environmentHttp.ts L946](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/environmentHttp.ts#L946) |
| `POST /api/voice/models/select` | 待移植 | EnvironmentHttpApi | [environmentHttp.ts L930](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/environmentHttp.ts#L930) |
| `POST /api/voice/post-process` | 待移植 | EnvironmentHttpApi | [environmentHttp.ts L988](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/environmentHttp.ts#L988) |
| `POST /api/voice/transcribe` | 待移植 | EnvironmentHttpApi | [environmentHttp.ts L978](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/environmentHttp.ts#L978) |
| `POST /oauth/mcp/approval` | 部分实现 | EnvironmentHttpApi | [environmentHttp.ts L706](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/environmentHttp.ts#L706) |
| `POST /oauth/mcp/decision` | 部分实现 | EnvironmentHttpApi | [environmentHttp.ts L715](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/environmentHttp.ts#L715) |
| `POST /oauth/mcp/register` | 部分实现 | EnvironmentHttpApi | [environmentHttp.ts L698](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/environmentHttp.ts#L698) |
| `POST /oauth/mcp/revoke` | 部分实现 | EnvironmentHttpApi | [environmentHttp.ts L731](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/environmentHttp.ts#L731) |
| `POST /oauth/mcp/token` | 部分实现 | EnvironmentHttpApi | [environmentHttp.ts L724](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/environmentHttp.ts#L724) |
| `POST /oauth/token` | 部分实现 | EnvironmentHttpApi | [environmentHttp.ts L611](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/environmentHttp.ts#L611) |
| `POST/GET/DELETE /mcp` | 部分实现 | MCP 会话和流式 HTTP | [McpHttpServer.ts L1537](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/apps/server/src/mcp/McpHttpServer.ts#L1537) |
| `PUT /api/hooks/:hookId/:token` | 待移植 | EnvironmentHttpApi | [environmentHttp.ts L1098](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/environmentHttp.ts#L1098) |

## MCP 工具

| 功能或入口 | 基线状态 | 说明 | 官方定义 |
|---|---|---|---|
| `t3_attachment_prepare_upload` | 待移植 | attachment | [tools.ts L34](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/apps/server/src/mcp/toolkits/attachment/tools.ts#L34) |
| `t3_attachment_discard` | 待移植 | attachment | [tools.ts L44](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/apps/server/src/mcp/toolkits/attachment/tools.ts#L44) |
| `t3_thread_send_attachments` | 待移植 | attachment | [tools.ts L50](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/apps/server/src/mcp/toolkits/attachment/tools.ts#L50) |
| `device_list` | 待移植 | device | [tools.ts L30](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/apps/server/src/mcp/toolkits/device/tools.ts#L30) |
| `device_open` | 待移植 | device | [tools.ts L51](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/apps/server/src/mcp/toolkits/device/tools.ts#L51) |
| `device_screenshot` | 待移植 | device | [tools.ts L73](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/apps/server/src/mcp/toolkits/device/tools.ts#L73) |
| `device_close` | 待移植 | device | [tools.ts L88](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/apps/server/src/mcp/toolkits/device/tools.ts#L88) |
| `t3_environment_read` | 待移植 | environment | [tools.ts L41](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/apps/server/src/mcp/toolkits/environment/tools.ts#L41) |
| `t3_environment_preferences_update` | 待移植 | environment | [tools.ts L56](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/apps/server/src/mcp/toolkits/environment/tools.ts#L56) |
| `t3_feedback` | 待移植 | feedback | [tools.ts L25](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/apps/server/src/mcp/toolkits/feedback/tools.ts#L25) |
| `html_preview` | 待移植 | html | [tools.ts L30](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/apps/server/src/mcp/toolkits/html/tools.ts#L30) |
| `html_render` | 待移植 | html | [tools.ts L79](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/apps/server/src/mcp/toolkits/html/tools.ts#L79) |
| `list_issues` | 待移植 | issues | [tools.ts L241](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/apps/server/src/mcp/toolkits/issues/tools.ts#L241) |
| `read_issue` | 待移植 | issues | [tools.ts L267](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/apps/server/src/mcp/toolkits/issues/tools.ts#L267) |
| `create_issue` | 待移植 | issues | [tools.ts L281](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/apps/server/src/mcp/toolkits/issues/tools.ts#L281) |
| `comment_on_issue` | 待移植 | issues | [tools.ts L307](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/apps/server/src/mcp/toolkits/issues/tools.ts#L307) |
| `set_issue_state` | 待移植 | issues | [tools.ts L323](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/apps/server/src/mcp/toolkits/issues/tools.ts#L323) |
| `link_issue` | 待移植 | issues | [tools.ts L341](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/apps/server/src/mcp/toolkits/issues/tools.ts#L341) |
| `unlink_issue` | 待移植 | issues | [tools.ts L355](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/apps/server/src/mcp/toolkits/issues/tools.ts#L355) |
| `list_thread_issues` | 待移植 | issues | [tools.ts L368](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/apps/server/src/mcp/toolkits/issues/tools.ts#L368) |
| `send_to_user` | 待移植 | message | [tools.ts L11](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/apps/server/src/mcp/toolkits/message/tools.ts#L11) |
| `orchestrator_capabilities` | 待移植 | orchestrator | [tools.ts L75](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/apps/server/src/mcp/toolkits/orchestrator/tools.ts#L75) |
| `delegate_task` | 待移植 | orchestrator | [tools.ts L89](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/apps/server/src/mcp/toolkits/orchestrator/tools.ts#L89) |
| `task_status` | 待移植 | orchestrator | [tools.ts L103](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/apps/server/src/mcp/toolkits/orchestrator/tools.ts#L103) |
| `task_cancel` | 待移植 | orchestrator | [tools.ts L118](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/apps/server/src/mcp/toolkits/orchestrator/tools.ts#L118) |
| `t3_workflow_stop` | 待移植 | orchestrator | [tools.ts L131](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/apps/server/src/mcp/toolkits/orchestrator/tools.ts#L131) |
| `t3_background_wait` | 待移植 | orchestrator | [tools.ts L146](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/apps/server/src/mcp/toolkits/orchestrator/tools.ts#L146) |
| `schedule_task` | 待移植 | orchestrator | [tools.ts L170](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/apps/server/src/mcp/toolkits/orchestrator/tools.ts#L170) |
| `list_scheduled_tasks` | 待移植 | orchestrator | [tools.ts L183](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/apps/server/src/mcp/toolkits/orchestrator/tools.ts#L183) |
| `delete_scheduled_task` | 待移植 | orchestrator | [tools.ts L197](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/apps/server/src/mcp/toolkits/orchestrator/tools.ts#L197) |
| `request_secret` | 待移植 | orchestrator | [tools.ts L209](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/apps/server/src/mcp/toolkits/orchestrator/tools.ts#L209) |
| `create_threads` | 待移植 | orchestrator | [tools.ts L224](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/apps/server/src/mcp/toolkits/orchestrator/tools.ts#L224) |
| `t3_thread_list` | 待移植 | orchestrator | [tools.ts L238](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/apps/server/src/mcp/toolkits/orchestrator/tools.ts#L238) |
| `t3_thread_read` | 待移植 | orchestrator | [tools.ts L252](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/apps/server/src/mcp/toolkits/orchestrator/tools.ts#L252) |
| `t3_thread_update` | 待移植 | orchestrator | [tools.ts L267](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/apps/server/src/mcp/toolkits/orchestrator/tools.ts#L267) |
| `t3_thread_send` | 待移植 | orchestrator | [tools.ts L284](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/apps/server/src/mcp/toolkits/orchestrator/tools.ts#L284) |
| `t3_thread_wait` | 待移植 | orchestrator | [tools.ts L297](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/apps/server/src/mcp/toolkits/orchestrator/tools.ts#L297) |
| `t3_thread_interrupt` | 待移植 | orchestrator | [tools.ts L311](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/apps/server/src/mcp/toolkits/orchestrator/tools.ts#L311) |
| `t3_environment_links` | 待移植 | orchestrator | [tools.ts L323](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/apps/server/src/mcp/toolkits/orchestrator/tools.ts#L323) |
| `t3_environment_link` | 待移植 | orchestrator | [tools.ts L337](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/apps/server/src/mcp/toolkits/orchestrator/tools.ts#L337) |
| `t3_environment_unlink` | 待移植 | orchestrator | [tools.ts L351](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/apps/server/src/mcp/toolkits/orchestrator/tools.ts#L351) |
| `preview_status` | 待移植 | preview | [tools.ts L60](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/apps/server/src/mcp/toolkits/preview/tools.ts#L60) |
| `preview_open` | 待移植 | preview | [tools.ts L78](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/apps/server/src/mcp/toolkits/preview/tools.ts#L78) |
| `preview_dialog` | 待移植 | preview | [tools.ts L94](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/apps/server/src/mcp/toolkits/preview/tools.ts#L94) |
| `preview_navigate` | 待移植 | preview | [tools.ts L105](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/apps/server/src/mcp/toolkits/preview/tools.ts#L105) |
| `preview_resize` | 待移植 | preview | [tools.ts L116](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/apps/server/src/mcp/toolkits/preview/tools.ts#L116) |
| `preview_set_appearance` | 待移植 | preview | [tools.ts L129](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/apps/server/src/mcp/toolkits/preview/tools.ts#L129) |
| `preview_snapshot` | 待移植 | preview | [tools.ts L146](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/apps/server/src/mcp/toolkits/preview/tools.ts#L146) |
| `preview_act` | 待移植 | preview | [tools.ts L169](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/apps/server/src/mcp/toolkits/preview/tools.ts#L169) |
| `preview_evaluate` | 待移植 | preview | [tools.ts L191](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/apps/server/src/mcp/toolkits/preview/tools.ts#L191) |
| `preview_wait_for` | 待移植 | preview | [tools.ts L202](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/apps/server/src/mcp/toolkits/preview/tools.ts#L202) |
| `preview_recording_start` | 待移植 | preview | [tools.ts L213](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/apps/server/src/mcp/toolkits/preview/tools.ts#L213) |
| `preview_recording_stop` | 待移植 | preview | [tools.ts L223](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/apps/server/src/mcp/toolkits/preview/tools.ts#L223) |
| `t3_preview_list` | 待移植 | previewControls | [tools.ts L26](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/apps/server/src/mcp/toolkits/previewControls/tools.ts#L26) |
| `t3_preview_close` | 待移植 | previewControls | [tools.ts L42](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/apps/server/src/mcp/toolkits/previewControls/tools.ts#L42) |
| `t3_project_list` | 部分实现 | project | [tools.ts L55](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/apps/server/src/mcp/toolkits/project/tools.ts#L55) |
| `t3_project_read` | 部分实现 | project | [tools.ts L70](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/apps/server/src/mcp/toolkits/project/tools.ts#L70) |
| `t3_project_create` | 待移植 | project | [tools.ts L80](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/apps/server/src/mcp/toolkits/project/tools.ts#L80) |
| `t3_project_update` | 待移植 | project | [tools.ts L92](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/apps/server/src/mcp/toolkits/project/tools.ts#L92) |
| `t3_project_delete` | 待移植 | project | [tools.ts L101](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/apps/server/src/mcp/toolkits/project/tools.ts#L101) |
| `t3_project_clone` | 待移植 | project | [tools.ts L115](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/apps/server/src/mcp/toolkits/project/tools.ts#L115) |
| `t3_thread_launch` | 待移植 | project | [tools.ts L131](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/apps/server/src/mcp/toolkits/project/tools.ts#L131) |
| `link_pull_request` | 待移植 | pullRequests | [tools.ts L313](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/apps/server/src/mcp/toolkits/pullRequests/tools.ts#L313) |
| `link_pull_requests` | 待移植 | pullRequests | [tools.ts L327](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/apps/server/src/mcp/toolkits/pullRequests/tools.ts#L327) |
| `unlink_pull_request` | 待移植 | pullRequests | [tools.ts L345](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/apps/server/src/mcp/toolkits/pullRequests/tools.ts#L345) |
| `unlink_pull_requests` | 待移植 | pullRequests | [tools.ts L359](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/apps/server/src/mcp/toolkits/pullRequests/tools.ts#L359) |
| `list_thread_pull_requests` | 待移植 | pullRequests | [tools.ts L377](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/apps/server/src/mcp/toolkits/pullRequests/tools.ts#L377) |
| `watch_pull_request` | 待移植 | pullRequests | [tools.ts L406](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/apps/server/src/mcp/toolkits/pullRequests/tools.ts#L406) |
| `unwatch_pull_request` | 待移植 | pullRequests | [tools.ts L421](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/apps/server/src/mcp/toolkits/pullRequests/tools.ts#L421) |
| `write_pull_request_guides` | 待移植 | pullRequests | [tools.ts L466](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/apps/server/src/mcp/toolkits/pullRequests/tools.ts#L466) |
| `read_pull_request_guide` | 待移植 | pullRequests | [tools.ts L483](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/apps/server/src/mcp/toolkits/pullRequests/tools.ts#L483) |
| `pull_request_read` | 待移植 | pullRequests | [tools.ts L637](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/apps/server/src/mcp/toolkits/pullRequests/tools.ts#L637) |
| `pull_request_list` | 待移植 | pullRequests | [tools.ts L660](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/apps/server/src/mcp/toolkits/pullRequests/tools.ts#L660) |
| `pull_request_create` | 待移植 | pullRequests | [tools.ts L681](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/apps/server/src/mcp/toolkits/pullRequests/tools.ts#L681) |
| `pull_request_update` | 待移植 | pullRequests | [tools.ts L710](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/apps/server/src/mcp/toolkits/pullRequests/tools.ts#L710) |
| `pull_request_respond` | 待移植 | pullRequests | [tools.ts L736](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/apps/server/src/mcp/toolkits/pullRequests/tools.ts#L736) |
| `pull_request_review` | 待移植 | pullRequests | [tools.ts L769](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/apps/server/src/mcp/toolkits/pullRequests/tools.ts#L769) |
| `pull_request_merge` | 部分实现 | pullRequests | [tools.ts L790](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/apps/server/src/mcp/toolkits/pullRequests/tools.ts#L790) |
| `ci_logs` | 待移植 | pullRequests | [tools.ts L845](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/apps/server/src/mcp/toolkits/pullRequests/tools.ts#L845) |
| `ci_rerun` | 待移植 | pullRequests | [tools.ts L867](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/apps/server/src/mcp/toolkits/pullRequests/tools.ts#L867) |
| `t3_theme_read` | 待移植 | theme | [tools.ts L27](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/apps/server/src/mcp/toolkits/theme/tools.ts#L27) |
| `t3_theme_set` | 待移植 | theme | [tools.ts L55](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/apps/server/src/mcp/toolkits/theme/tools.ts#L55) |
| `t3_thread_organize` | 待移植 | thread | [tools.ts L34](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/apps/server/src/mcp/toolkits/thread/tools.ts#L34) |
| `t3_queue` | 部分实现 | thread | [tools.ts L85](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/apps/server/src/mcp/toolkits/thread/tools.ts#L85) |
| `t3_pending_request` | 待移植 | thread | [tools.ts L130](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/apps/server/src/mcp/toolkits/thread/tools.ts#L130) |
| `t3_thread_configure` | 待移植 | thread | [tools.ts L156](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/apps/server/src/mcp/toolkits/thread/tools.ts#L156) |
| `t3_thread_transfer` | 待移植 | thread | [tools.ts L169](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/apps/server/src/mcp/toolkits/thread/tools.ts#L169) |
| `t3_thread_search` | 待移植 | thread | [tools.ts L196](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/apps/server/src/mcp/toolkits/thread/tools.ts#L196) |
| `run_scheduled_task_now` | 待移植 | thread | [tools.ts L224](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/apps/server/src/mcp/toolkits/thread/tools.ts#L224) |
| `t3_submit_output` | 待移植 | thread | [tools.ts L246](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/apps/server/src/mcp/toolkits/thread/tools.ts#L246) |
| `tool_search` | 待移植 | toolSearch | [tools.ts L8](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/apps/server/src/mcp/toolkits/toolSearch/tools.ts#L8) |
| `t3_workflow` | 待移植 | workflow | [tools.ts L18](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/apps/server/src/mcp/toolkits/workflow/tools.ts#L18) |
| `t3_worktree_handoff` | 待移植 | worktree | [tools.ts L28](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/apps/server/src/mcp/toolkits/worktree/tools.ts#L28) |
| `t3_worktree_status` | 待移植 | worktree | [tools.ts L44](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/apps/server/src/mcp/toolkits/worktree/tools.ts#L44) |
| `t3_worktree_list` | 待移植 | worktree | [tools.ts L63](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/apps/server/src/mcp/toolkits/worktree/tools.ts#L63) |

## 公开线程命令

| 功能或入口 | 基线状态 | 说明 | 官方定义 |
|---|---|---|---|
| `thread.stop` | 部分实现 | 按源码契约验收 | [orchestrationV2.ts L3318](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/orchestrationV2.ts#L3318) |
| `thread.create` | 部分实现 | 按源码契约验收 | [orchestrationV2.ts L3329](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/orchestrationV2.ts#L3329) |
| `thread.archive` | 部分实现 | 按源码契约验收 | [orchestrationV2.ts L3376](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/orchestrationV2.ts#L3376) |
| `thread.guest-share.close` | 待移植 | 按源码契约验收 | [orchestrationV2.ts L3381](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/orchestrationV2.ts#L3381) |
| `thread.guest-message.dismiss` | 待移植 | 按源码契约验收 | [orchestrationV2.ts L3386](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/orchestrationV2.ts#L3386) |
| `thread.unarchive` | 部分实现 | 按源码契约验收 | [orchestrationV2.ts L3392](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/orchestrationV2.ts#L3392) |
| `thread.delete` | 待移植 | 按源码契约验收 | [orchestrationV2.ts L3397](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/orchestrationV2.ts#L3397) |
| `thread.settle` | 部分实现 | 按源码契约验收 | [orchestrationV2.ts L3404](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/orchestrationV2.ts#L3404) |
| `thread.auto-settle` | 部分实现 | 按源码契约验收 | [orchestrationV2.ts L3412](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/orchestrationV2.ts#L3412) |
| `thread.unsettle` | 部分实现 | 按源码契约验收 | [orchestrationV2.ts L3419](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/orchestrationV2.ts#L3419) |
| `thread.snooze` | 部分实现 | 按源码契约验收 | [orchestrationV2.ts L3427](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/orchestrationV2.ts#L3427) |
| `thread.unsnooze` | 部分实现 | 按源码契约验收 | [orchestrationV2.ts L3433](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/orchestrationV2.ts#L3433) |
| `thread.auto-settle.set` | 部分实现 | 按源码契约验收 | [orchestrationV2.ts L3439](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/orchestrationV2.ts#L3439) |
| `thread.pin` | 部分实现 | 按源码契约验收 | [orchestrationV2.ts L3445](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/orchestrationV2.ts#L3445) |
| `thread.unpin` | 部分实现 | 按源码契约验收 | [orchestrationV2.ts L3451](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/orchestrationV2.ts#L3451) |
| `thread.tag.set` | 部分实现 | 按源码契约验收 | [orchestrationV2.ts L3456](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/orchestrationV2.ts#L3456) |
| `thread.pin.reorder` | 部分实现 | 按源码契约验收 | [orchestrationV2.ts L3463](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/orchestrationV2.ts#L3463) |
| `thread.active.reorder` | 部分实现 | 按源码契约验收 | [orchestrationV2.ts L3469](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/orchestrationV2.ts#L3469) |
| `thread.visit` | 部分实现 | 按源码契约验收 | [orchestrationV2.ts L3475](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/orchestrationV2.ts#L3475) |
| `thread.mark-unread` | 部分实现 | 按源码契约验收 | [orchestrationV2.ts L3485](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/orchestrationV2.ts#L3485) |
| `thread.metadata.update` | 部分实现 | 按源码契约验收 | [orchestrationV2.ts L3490](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/orchestrationV2.ts#L3490) |
| `thread.pull-request.link` | 部分实现 | 按源码契约验收 | [orchestrationV2.ts L3508](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/orchestrationV2.ts#L3508) |
| `thread.pull-request.unlink` | 部分实现 | 按源码契约验收 | [orchestrationV2.ts L3517](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/orchestrationV2.ts#L3517) |
| `thread.pull-request-link.sync` | 部分实现 | 按源码契约验收 | [orchestrationV2.ts L3523](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/orchestrationV2.ts#L3523) |
| `thread.issue.link` | 部分实现 | 按源码契约验收 | [orchestrationV2.ts L3531](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/orchestrationV2.ts#L3531) |
| `thread.issue.unlink` | 部分实现 | 按源码契约验收 | [orchestrationV2.ts L3542](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/orchestrationV2.ts#L3542) |
| `thread.pull-request.watch` | 待移植 | 按源码契约验收 | [orchestrationV2.ts L3548](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/orchestrationV2.ts#L3548) |
| `thread.pull-request.sync` | 部分实现 | 按源码契约验收 | [orchestrationV2.ts L3566](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/orchestrationV2.ts#L3566) |
| `thread.title.regeneration.complete` | 待移植 | 按源码契约验收 | [orchestrationV2.ts L3582](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/orchestrationV2.ts#L3582) |
| `thread.runtime-mode.set` | 部分实现 | 按源码契约验收 | [orchestrationV2.ts L3590](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/orchestrationV2.ts#L3590) |
| `thread.interaction-mode.set` | 部分实现 | 按源码契约验收 | [orchestrationV2.ts L3596](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/orchestrationV2.ts#L3596) |
| `thread.model-selection.set` | 部分实现 | 按源码契约验收 | [orchestrationV2.ts L3602](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/orchestrationV2.ts#L3602) |
| `provider-session.detach` | 部分实现 | 按源码契约验收 | [orchestrationV2.ts L3608](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/orchestrationV2.ts#L3608) |
| `message.dispatch` | 部分实现 | 按源码契约验收 | [orchestrationV2.ts L3615](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/orchestrationV2.ts#L3615) |
| `prepared-run.release` | 待移植 | 按源码契约验收 | [orchestrationV2.ts L3664](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/orchestrationV2.ts#L3664) |
| `notification.delivery.accept` | 待移植 | 按源码契约验收 | [orchestrationV2.ts L3670](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/orchestrationV2.ts#L3670) |
| `prepared-run.progress` | 待移植 | 按源码契约验收 | [orchestrationV2.ts L3676](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/orchestrationV2.ts#L3676) |
| `prepared-run.fail` | 待移植 | 按源码契约验收 | [orchestrationV2.ts L3683](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/orchestrationV2.ts#L3683) |
| `prepared-run.retry` | 待移植 | 按源码契约验收 | [orchestrationV2.ts L3690](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/orchestrationV2.ts#L3690) |
| `subagent.stop` | 部分实现 | 按源码契约验收 | [orchestrationV2.ts L3696](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/orchestrationV2.ts#L3696) |
| `run.interrupt` | 部分实现 | 按源码契约验收 | [orchestrationV2.ts L3703](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/orchestrationV2.ts#L3703) |
| `queued-message.promote-to-steer` | 部分实现 | 按源码契约验收 | [orchestrationV2.ts L3711](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/orchestrationV2.ts#L3711) |
| `queue.resume` | 部分实现 | 按源码契约验收 | [orchestrationV2.ts L3718](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/orchestrationV2.ts#L3718) |
| `queued-run.start` | 部分实现 | 按源码契约验收 | [orchestrationV2.ts L3723](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/orchestrationV2.ts#L3723) |
| `queued-run.reorder` | 部分实现 | 按源码契约验收 | [orchestrationV2.ts L3729](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/orchestrationV2.ts#L3729) |
| `queued-run.cancel` | 部分实现 | 按源码契约验收 | [orchestrationV2.ts L3736](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/orchestrationV2.ts#L3736) |
| `queued-run.edit` | 部分实现 | 按源码契约验收 | [orchestrationV2.ts L3742](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/orchestrationV2.ts#L3742) |
| `runtime-request.respond` | 部分实现 | 按源码契约验收 | [orchestrationV2.ts L3753](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/orchestrationV2.ts#L3753) |
| `thread.user-input.dismiss` | 待移植 | 按源码契约验收 | [orchestrationV2.ts L3763](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/orchestrationV2.ts#L3763) |
| `checkpoint.rollback` | 部分实现 | 按源码契约验收 | [orchestrationV2.ts L3769](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/orchestrationV2.ts#L3769) |
| `thread.fork` | 待移植 | 按源码契约验收 | [orchestrationV2.ts L3777](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/orchestrationV2.ts#L3777) |
| `thread.merge_back` | 待移植 | 按源码契约验收 | [orchestrationV2.ts L3788](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/orchestrationV2.ts#L3788) |
| `delegated_task.request` | 待移植 | 按源码契约验收 | [orchestrationV2.ts L3797](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/orchestrationV2.ts#L3797) |
| `delegated_task.wake-policy` | 待移植 | 按源码契约验收 | [orchestrationV2.ts L3814](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/orchestrationV2.ts#L3814) |
| `delegated_task.completion-delivery.acknowledge` | 待移植 | 按源码契约验收 | [orchestrationV2.ts L3821](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/orchestrationV2.ts#L3821) |
| `delegated_task.completion-delivery.dispose` | 待移植 | 按源码契约验收 | [orchestrationV2.ts L3828](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/orchestrationV2.ts#L3828) |
| `thread.created.record` | 待移植 | 按源码契约验收 | [orchestrationV2.ts L3834](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/orchestrationV2.ts#L3834) |
| `provider.switch` | 部分实现 | 按源码契约验收 | [orchestrationV2.ts L3844](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/orchestrationV2.ts#L3844) |

## 内部线程命令

| 功能或入口 | 基线状态 | 说明 | 官方定义 |
|---|---|---|---|
| `run.output.submit` | 待移植 | 按源码契约验收 | [orchestrationV2.ts L3856](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/orchestrationV2.ts#L3856) |
| `thread.guest-share.open` | 待移植 | 按源码契约验收 | [orchestrationV2.ts L3864](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/orchestrationV2.ts#L3864) |
| `thread.guest-share.redeem` | 待移植 | 按源码契约验收 | [orchestrationV2.ts L3872](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/orchestrationV2.ts#L3872) |
| `thread.guest-message.submit` | 待移植 | 按源码契约验收 | [orchestrationV2.ts L3879](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/orchestrationV2.ts#L3879) |
| `thread.project.adopt-folder` | 部分实现 | 按源码契约验收 | [orchestrationV2.ts L3889](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/orchestrationV2.ts#L3889) |
| `thread.pull-request-watch.checks-reopen` | 待移植 | 按源码契约验收 | [orchestrationV2.ts L3899](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/orchestrationV2.ts#L3899) |
| `thread.pull-request-watch.sync` | 待移植 | 按源码契约验收 | [orchestrationV2.ts L3904](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/orchestrationV2.ts#L3904) |
| `delegated_task.remote.request` | 待移植 | 按源码契约验收 | [orchestrationV2.ts L3949](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/orchestrationV2.ts#L3949) |
| `delegated_task.remote.complete` | 待移植 | 按源码契约验收 | [orchestrationV2.ts L3968](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/orchestrationV2.ts#L3968) |
| `delegated_task.remote.stop` | 待移植 | 按源码契约验收 | [orchestrationV2.ts L3991](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/orchestrationV2.ts#L3991) |
| `checkpoint.rollback.fail` | 部分实现 | 按源码契约验收 | [orchestrationV2.ts L3997](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/orchestrationV2.ts#L3997) |
| `runtime-request.delivery.fail` | 待移植 | 按源码契约验收 | [orchestrationV2.ts L4005](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/orchestrationV2.ts#L4005) |
| `thread.interrupt.unresponsive` | 待移植 | 按源码契约验收 | [orchestrationV2.ts L4012](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/orchestrationV2.ts#L4012) |
| `thread.background-work.settle` | 待移植 | 按源码契约验收 | [orchestrationV2.ts L4019](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/orchestrationV2.ts#L4019) |
| `secret_request.record` | 待移植 | 按源码契约验收 | [orchestrationV2.ts L4043](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/orchestrationV2.ts#L4043) |
| `feedback_request.record` | 待移植 | 按源码契约验收 | [orchestrationV2.ts L4059](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/orchestrationV2.ts#L4059) |
| `link_request.record` | 待移植 | 按源码契约验收 | [orchestrationV2.ts L4074](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/orchestrationV2.ts#L4074) |

## 线程领域事件

| 功能或入口 | 基线状态 | 说明 | 官方定义 |
|---|---|---|---|
| `thread.created` | 部分实现 | 按源码契约验收 | [orchestrationV2.ts L2200](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/orchestrationV2.ts#L2200) |
| `thread.archived` | 部分实现 | 按源码契约验收 | [orchestrationV2.ts L2205](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/orchestrationV2.ts#L2205) |
| `thread.unarchived` | 部分实现 | 按源码契约验收 | [orchestrationV2.ts L2205](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/orchestrationV2.ts#L2205) |
| `thread.deleted` | 待移植 | 按源码契约验收 | [orchestrationV2.ts L2205](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/orchestrationV2.ts#L2205) |
| `thread.settled` | 部分实现 | 按源码契约验收 | [orchestrationV2.ts L2205](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/orchestrationV2.ts#L2205) |
| `thread.unsettled` | 部分实现 | 按源码契约验收 | [orchestrationV2.ts L2205](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/orchestrationV2.ts#L2205) |
| `thread.snoozed` | 部分实现 | 按源码契约验收 | [orchestrationV2.ts L2205](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/orchestrationV2.ts#L2205) |
| `thread.unsnoozed` | 部分实现 | 按源码契约验收 | [orchestrationV2.ts L2205](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/orchestrationV2.ts#L2205) |
| `thread.pinned` | 部分实现 | 按源码契约验收 | [orchestrationV2.ts L2205](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/orchestrationV2.ts#L2205) |
| `thread.auto-settle-set` | 部分实现 | 按源码契约验收 | [orchestrationV2.ts L2205](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/orchestrationV2.ts#L2205) |
| `thread.unpinned` | 部分实现 | 按源码契约验收 | [orchestrationV2.ts L2205](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/orchestrationV2.ts#L2205) |
| `thread.pin-reordered` | 部分实现 | 按源码契约验收 | [orchestrationV2.ts L2205](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/orchestrationV2.ts#L2205) |
| `thread.active-reordered` | 部分实现 | 按源码契约验收 | [orchestrationV2.ts L2205](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/orchestrationV2.ts#L2205) |
| `thread.tags-updated` | 部分实现 | 按源码契约验收 | [orchestrationV2.ts L2205](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/orchestrationV2.ts#L2205) |
| `thread.visited` | 待移植 | 按源码契约验收 | [orchestrationV2.ts L2205](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/orchestrationV2.ts#L2205) |
| `thread.marked-unread` | 部分实现 | 按源码契约验收 | [orchestrationV2.ts L2205](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/orchestrationV2.ts#L2205) |
| `thread.metadata-updated` | 部分实现 | 按源码契约验收 | [orchestrationV2.ts L2205](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/orchestrationV2.ts#L2205) |
| `thread.pull-request-synced` | 部分实现 | 按源码契约验收 | [orchestrationV2.ts L2205](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/orchestrationV2.ts#L2205) |
| `thread.issue-synced` | 部分实现 | 按源码契约验收 | [orchestrationV2.ts L2205](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/orchestrationV2.ts#L2205) |
| `thread.runtime-mode-updated` | 部分实现 | 按源码契约验收 | [orchestrationV2.ts L2205](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/orchestrationV2.ts#L2205) |
| `thread.interaction-mode-updated` | 部分实现 | 按源码契约验收 | [orchestrationV2.ts L2205](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/orchestrationV2.ts#L2205) |
| `thread.model-selection-updated` | 部分实现 | 按源码契约验收 | [orchestrationV2.ts L2205](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/orchestrationV2.ts#L2205) |
| `thread.provider-switched` | 部分实现 | 按源码契约验收 | [orchestrationV2.ts L2205](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/orchestrationV2.ts#L2205) |
| `thread.guest-share-updated` | 待移植 | 按源码契约验收 | [orchestrationV2.ts L2205](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/orchestrationV2.ts#L2205) |
| `thread.pull-request-link-updated` | 部分实现 | 按源码契约验收 | [orchestrationV2.ts L2234](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/orchestrationV2.ts#L2234) |
| `thread.visit-recorded` | 部分实现 | 按源码契约验收 | [orchestrationV2.ts L2239](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/orchestrationV2.ts#L2239) |
| `run.created` | 部分实现 | 按源码契约验收 | [orchestrationV2.ts L2244](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/orchestrationV2.ts#L2244) |
| `run.updated` | 部分实现 | 按源码契约验收 | [orchestrationV2.ts L2249](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/orchestrationV2.ts#L2249) |
| `run.background-work-cancelled` | 部分实现 | 按源码契约验收 | [orchestrationV2.ts L2254](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/orchestrationV2.ts#L2254) |
| `run.output-submitted` | 待移植 | 按源码契约验收 | [orchestrationV2.ts L2259](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/orchestrationV2.ts#L2259) |
| `run-attempt.created` | 部分实现 | 按源码契约验收 | [orchestrationV2.ts L2264](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/orchestrationV2.ts#L2264) |
| `run-attempt.updated` | 部分实现 | 按源码契约验收 | [orchestrationV2.ts L2269](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/orchestrationV2.ts#L2269) |
| `node.updated` | 部分实现 | 按源码契约验收 | [orchestrationV2.ts L2274](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/orchestrationV2.ts#L2274) |
| `subagent.updated` | 部分实现 | 按源码契约验收 | [orchestrationV2.ts L2279](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/orchestrationV2.ts#L2279) |
| `provider-session.attached` | 部分实现 | 按源码契约验收 | [orchestrationV2.ts L2284](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/orchestrationV2.ts#L2284) |
| `provider-session.updated` | 部分实现 | 按源码契约验收 | [orchestrationV2.ts L2284](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/orchestrationV2.ts#L2284) |
| `provider-session.detached` | 部分实现 | 按源码契约验收 | [orchestrationV2.ts L2289](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/orchestrationV2.ts#L2289) |
| `provider-thread.updated` | 部分实现 | 按源码契约验收 | [orchestrationV2.ts L2294](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/orchestrationV2.ts#L2294) |
| `provider-turn.updated` | 部分实现 | 按源码契约验收 | [orchestrationV2.ts L2299](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/orchestrationV2.ts#L2299) |
| `runtime-request.updated` | 部分实现 | 按源码契约验收 | [orchestrationV2.ts L2304](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/orchestrationV2.ts#L2304) |
| `message.updated` | 部分实现 | 按源码契约验收 | [orchestrationV2.ts L2309](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/orchestrationV2.ts#L2309) |
| `turn-item.updated` | 部分实现 | 按源码契约验收 | [orchestrationV2.ts L2314](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/orchestrationV2.ts#L2314) |
| `plan.updated` | 部分实现 | 按源码契约验收 | [orchestrationV2.ts L2319](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/orchestrationV2.ts#L2319) |
| `checkpoint-scope.created` | 部分实现 | 按源码契约验收 | [orchestrationV2.ts L2324](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/orchestrationV2.ts#L2324) |
| `checkpoint.captured` | 部分实现 | 按源码契约验收 | [orchestrationV2.ts L2329](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/orchestrationV2.ts#L2329) |
| `checkpoint.rollback-requested` | 部分实现 | 按源码契约验收 | [orchestrationV2.ts L2334](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/orchestrationV2.ts#L2334) |
| `context-handoff.updated` | 待移植 | 按源码契约验收 | [orchestrationV2.ts L2339](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/orchestrationV2.ts#L2339) |
| `context-transfer.created` | 待移植 | 按源码契约验收 | [orchestrationV2.ts L2344](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/orchestrationV2.ts#L2344) |
| `context-transfer.updated` | 待移植 | 按源码契约验收 | [orchestrationV2.ts L2349](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/orchestrationV2.ts#L2349) |

## 项目命令

| 功能或入口 | 基线状态 | 说明 | 官方定义 |
|---|---|---|---|
| `project.create` | 部分实现 | 按源码契约验收 | [project.ts L244](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/project.ts#L244) |
| `project.update` | 部分实现 | 按源码契约验收 | [project.ts L250](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/project.ts#L250) |
| `project.delete` | 部分实现 | 按源码契约验收 | [project.ts L259](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/project.ts#L259) |

## 项目领域事件

| 功能或入口 | 基线状态 | 说明 | 官方定义 |
|---|---|---|---|
| `project.created` | 部分实现 | 按源码契约验收 | [applicationEvent.ts L91](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/applicationEvent.ts#L91) |
| `project.meta-updated` | 部分实现 | 按源码契约验收 | [applicationEvent.ts L98](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/applicationEvent.ts#L98) |
| `project.deleted` | 部分实现 | 按源码契约验收 | [applicationEvent.ts L105](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/applicationEvent.ts#L105) |

## 发布版 CLI

| 功能或入口 | 基线状态 | 说明 | 官方定义 |
|---|---|---|---|
| `(默认启动)` | 部分实现 | `t3go <subcommand> [flags] [<cwd>]` --mode --port --host --base-dir --dev-url --no-browser --bootstrap-fd --auto-bootstrap-project-from-cwd --log-websocket-events --log-ws-events --tailscale-serve --tailscale-serve-port --lan | [binCli.ts L73](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/apps/server/src/binCli.ts#L73) |
| `app` | 待移植 | `t3go app [flags] [<path>]` --base-dir | [app.ts L272](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/apps/server/src/cli/app.ts#L272) |
| `auth` | 部分实现 | `t3go auth <subcommand> [flags]`  | [auth.ts L383](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/apps/server/src/cli/auth.ts#L383) |
| `auth connect-device` | 部分实现 | `t3go auth connect-device <subcommand> [flags]`  | [auth.ts L284](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/apps/server/src/cli/auth.ts#L284) |
| `auth connect-device approve` | 部分实现 | `t3go auth connect-device approve [flags] <code>` --base-dir --dev-url | [auth.ts L219](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/apps/server/src/cli/auth.ts#L219) |
| `auth connect-device list` | 部分实现 | `t3go auth connect-device list [flags]` --base-dir --dev-url --json | [auth.ts L192](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/apps/server/src/cli/auth.ts#L192) |
| `auth connect-device revoke` | 部分实现 | `t3go auth connect-device revoke [flags] <code>` --base-dir --dev-url | [auth.ts L251](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/apps/server/src/cli/auth.ts#L251) |
| `auth pairing` | 部分实现 | `t3go auth pairing <subcommand> [flags]`  | [auth.ts L187](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/apps/server/src/cli/auth.ts#L187) |
| `auth pairing create` | 部分实现 | `t3go auth pairing create [flags]` --base-dir --dev-url --scope --ttl --label --base-url --json | [auth.ts L103](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/apps/server/src/cli/auth.ts#L103) |
| `auth pairing list` | 部分实现 | `t3go auth pairing list [flags]` --base-dir --dev-url --json | [auth.ts L136](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/apps/server/src/cli/auth.ts#L136) |
| `auth pairing revoke` | 部分实现 | `t3go auth pairing revoke [flags] <id>` --base-dir --dev-url | [auth.ts L158](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/apps/server/src/cli/auth.ts#L158) |
| `auth session` | 部分实现 | `t3go auth session <subcommand> [flags]`  | [auth.ts L378](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/apps/server/src/cli/auth.ts#L378) |
| `auth session issue` | 部分实现 | `t3go auth session issue [flags]` --base-dir --dev-url --scope --ttl --label --subject --token-only --json | [auth.ts L293](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/apps/server/src/cli/auth.ts#L293) |
| `auth session list` | 部分实现 | `t3go auth session list [flags]` --base-dir --dev-url --json | [auth.ts L328](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/apps/server/src/cli/auth.ts#L328) |
| `auth session revoke` | 部分实现 | `t3go auth session revoke [flags] <session-id>` --base-dir --dev-url | [auth.ts L348](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/apps/server/src/cli/auth.ts#L348) |
| `browser` | 待移植 | `t3go browser <subcommand> [flags]`  | [browser.ts L256](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/apps/server/src/cli/browser.ts#L256) |
| `browser setup` | 待移植 | `t3go browser setup [flags]` --base-dir | [browser.ts L106](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/apps/server/src/cli/browser.ts#L106) |
| `connect` | 待移植 | `t3go connect <subcommand> [flags]` --base-dir --headless | [up.ts L495](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/apps/server/src/cli/up.ts#L495) |
| `connect link` | 待移植 | `t3go connect link [flags]` --base-dir --headless --publish-only | [connect.ts L633](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/apps/server/src/cli/connect.ts#L633) |
| `connect login` | 待移植 | `t3go connect login [flags]` --base-dir --headless | [connect.ts L615](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/apps/server/src/cli/connect.ts#L615) |
| `connect logout` | 待移植 | `t3go connect logout [flags]` --base-dir | [connect.ts L815](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/apps/server/src/cli/connect.ts#L815) |
| `connect publish` | 待移植 | `t3go connect publish [flags]` --base-dir --disable | [connect.ts L743](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/apps/server/src/cli/connect.ts#L743) |
| `connect status` | 待移植 | `t3go connect status [flags]` --base-dir --json | [connect.ts L669](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/apps/server/src/cli/connect.ts#L669) |
| `connect unlink` | 待移植 | `t3go connect unlink [flags]` --base-dir | [connect.ts L806](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/apps/server/src/cli/connect.ts#L806) |
| `doctor` | 部分实现 | `t3go doctor [flags]` --base-dir --fix --dry-run | [doctor.ts L195](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/apps/server/src/cli/doctor.ts#L195) |
| `environment` | 待移植 | `t3go environment <subcommand> [flags]`  | [environment.ts L321](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/apps/server/src/cli/environment.ts#L321) |
| `environment link` | 待移植 | `t3go environment link [flags] [<url>]` --base-dir --dev-url --url --pairing-code --from --access | [environment.ts L208](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/apps/server/src/cli/environment.ts#L208) |
| `environment list` | 待移植 | `t3go environment list [flags]` --base-dir --dev-url --json | [environment.ts L279](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/apps/server/src/cli/environment.ts#L279) |
| `environment unlink` | 待移植 | `t3go environment unlink [flags] <environment-id>` --base-dir --dev-url | [environment.ts L294](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/apps/server/src/cli/environment.ts#L294) |
| `feedback` | 待移植 | `t3go feedback <subcommand> [flags]` --base-dir --kind --subject --expected --actual --workaround | [feedback.ts L121](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/apps/server/src/cli/feedback.ts#L121) |
| `feedback list` | 待移植 | `t3go feedback list [flags]` --base-dir --dev-url --json | [feedback.ts L78](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/apps/server/src/cli/feedback.ts#L78) |
| `install` | 待移植 | `t3go install [flags]`  | [install.ts L224](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/apps/server/src/cli/install.ts#L224) |
| `pair` | 部分实现 | `t3go pair [flags]` --base-dir --scope --ttl --label --tailscale --tailscale-serve-port | [pair.ts L531](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/apps/server/src/cli/pair.ts#L531) |
| `policy` | 部分实现 | `t3go policy <subcommand> [flags]`  | [policy.ts L183](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/apps/server/src/cli/policy.ts#L183) |
| `policy check` | 部分实现 | `t3go policy check [flags] <file>`  | [policy.ts L93](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/apps/server/src/cli/policy.ts#L93) |
| `policy settings` | 部分实现 | `t3go policy settings [flags]`  | [policy.ts L178](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/apps/server/src/cli/policy.ts#L178) |
| `policy show` | 部分实现 | `t3go policy show [flags]` --base-dir | [policy.ts L71](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/apps/server/src/cli/policy.ts#L71) |
| `policy templates` | 部分实现 | `t3go policy templates [flags] <directory>` --policy | [policy.ts L119](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/apps/server/src/cli/policy.ts#L119) |
| `project` | 部分实现 | `t3go project <subcommand> [flags]`  | [project.ts L564](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/apps/server/src/cli/project.ts#L564) |
| `project add` | 部分实现 | `t3go project add [flags] <path>` --base-dir --title --track | [project.ts L370](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/apps/server/src/cli/project.ts#L370) |
| `project remove` | 部分实现 | `t3go project remove [flags] <project>` --base-dir --force | [project.ts L484](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/apps/server/src/cli/project.ts#L484) |
| `project rename` | 部分实现 | `t3go project rename [flags] <project> <title>` --base-dir | [project.ts L523](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/apps/server/src/cli/project.ts#L523) |
| `serve` | 部分实现 | `t3go serve [flags] [<cwd>]` --mode --port --host --base-dir --dev-url --no-browser --bootstrap-fd --log-websocket-events --log-ws-events --tailscale-serve --tailscale-serve-port --lan | [server.ts L78](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/apps/server/src/cli/server.ts#L78) |
| `service` | 待移植 | `t3go service <subcommand> [flags]`  | [service.ts L491](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/apps/server/src/cli/service.ts#L491) |
| `service install` | 待移植 | `t3go service install [flags]` --base-dir --allow-downgrade | [service.ts L246](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/apps/server/src/cli/service.ts#L246) |
| `service protect` | 待移植 | `t3go service protect [flags]` --base-dir --undo --yes | [service.ts L384](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/apps/server/src/cli/service.ts#L384) |
| `service restart` | 待移植 | `t3go service restart [flags]` --base-dir | [service.ts L294](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/apps/server/src/cli/service.ts#L294) |
| `service status` | 待移植 | `t3go service status [flags]` --base-dir | [service.ts L348](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/apps/server/src/cli/service.ts#L348) |
| `service uninstall` | 待移植 | `t3go service uninstall [flags]` --base-dir | [service.ts L321](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/apps/server/src/cli/service.ts#L321) |
| `status` | 待移植 | `t3go status [flags]` --base-dir --json | [up.ts L532](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/apps/server/src/cli/up.ts#L532) |
| `theme` | 部分实现 | `t3go theme <subcommand> [flags]`  | [theme.ts L563](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/apps/server/src/cli/theme.ts#L563) |
| `theme clear` | 部分实现 | `t3go theme clear [flags]` --base-dir | [theme.ts L523](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/apps/server/src/cli/theme.ts#L523) |
| `theme set` | 部分实现 | `t3go theme set [flags] <theme>` --base-dir --id | [theme.ts L442](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/apps/server/src/cli/theme.ts#L442) |
| `theme show` | 部分实现 | `t3go theme show [flags]` --base-dir | [theme.ts L534](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/apps/server/src/cli/theme.ts#L534) |
| `thread` | 待移植 | `t3go thread <subcommand> [flags]`  | [thread.ts L1113](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/apps/server/src/cli/thread.ts#L1113) |
| `thread list` | 待移植 | `t3go thread list [flags]` --base-dir --project --json | [thread.ts L881](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/apps/server/src/cli/thread.ts#L881) |
| `thread send` | 待移植 | `t3go thread send [flags] <thread> <message>` --base-dir --output-schema --wait --json | [thread.ts L1006](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/apps/server/src/cli/thread.ts#L1006) |
| `thread show` | 待移植 | `t3go thread show [flags] <thread>` --base-dir --messages --json | [thread.ts L1049](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/apps/server/src/cli/thread.ts#L1049) |
| `thread start` | 待移植 | `t3go thread start [flags] <project> <message>` --base-dir --title --generate-title --provider --model --option --worktree --branch --output-schema --wait --json | [thread.ts L919](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/apps/server/src/cli/thread.ts#L919) |
| `trace` | 部分实现 | `t3go trace <subcommand> [flags]`  | [trace.ts L222](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/apps/server/src/cli/trace.ts#L222) |
| `trace summary` | 部分实现 | `t3go trace summary [flags]` --base-dir --since --limit | [trace.ts L178](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/apps/server/src/cli/trace.ts#L178) |
| `triage` | 待移植 | `t3go triage [flags]` --base-dir --agent --model | [triage.ts L172](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/apps/server/src/cli/triage.ts#L172) |
| `uninstall` | 待移植 | `t3go uninstall [flags]` --base-dir --yes | [uninstall.ts L186](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/apps/server/src/cli/uninstall.ts#L186) |
| `up` | 待移植 | `t3go up [flags]` --base-dir --connect --no-connect --lan --no-lan --yes --headless | [up.ts L458](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/apps/server/src/cli/up.ts#L458) |
| `update` | 待移植 | `t3go update [flags] [<version>]` --base-dir --channel --allow-downgrade --yes | [update.ts L276](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/apps/server/src/cli/update.ts#L276) |
| `workflow` | 待移植 | `t3go workflow <subcommand> [flags]`  | [workflow.ts L479](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/apps/server/src/cli/workflow.ts#L479) |
| `workflow cancel` | 待移植 | `t3go workflow cancel [flags] <run>` --base-dir --reason --json | [workflow.ts L208](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/apps/server/src/cli/workflow.ts#L208) |
| `workflow hooks` | 待移植 | `t3go workflow hooks [flags]` --base-dir --json | [workflow.ts L380](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/apps/server/src/cli/workflow.ts#L380) |
| `workflow list` | 待移植 | `t3go workflow list [flags]` --base-dir --status --tag --subject --json | [environment.ts L279](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/apps/server/src/cli/environment.ts#L279) |
| `workflow questions` | 待移植 | `t3go workflow questions [flags]` --base-dir --kind --json | [workflow.ts L350](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/apps/server/src/cli/workflow.ts#L350) |
| `workflow resume` | 待移植 | `t3go workflow resume [flags] <run>` --base-dir --json | [workflow.ts L195](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/apps/server/src/cli/workflow.ts#L195) |
| `workflow show` | 待移植 | `t3go workflow show [flags] <run>` --base-dir --json | [workflow.ts L143](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/apps/server/src/cli/workflow.ts#L143) |
| `workflow signal` | 待移植 | `t3go workflow signal [flags] <value>` --base-dir --run --wait --workflow --channel --id | [workflow.ts L223](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/apps/server/src/cli/workflow.ts#L223) |
| `workflow start` | 待移植 | `t3go workflow start [flags] <workflow>` --base-dir --input --key --json | [workflow.ts L63](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/apps/server/src/cli/workflow.ts#L63) |
| `workflow store` | 待移植 | `t3go workflow store <subcommand> [flags]`  | [workflow.ts L474](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/apps/server/src/cli/workflow.ts#L474) |
| `workflow store delete` | 待移植 | `t3go workflow store delete [flags] <key>` --base-dir | [workflow.ts L458](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/apps/server/src/cli/workflow.ts#L458) |
| `workflow store list` | 待移植 | `t3go workflow store list [flags] [<prefix>]` --base-dir --json | [workflow.ts L406](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/apps/server/src/cli/workflow.ts#L406) |
| `workflow store set` | 待移植 | `t3go workflow store set [flags] <key> <value>` --base-dir | [workflow.ts L434](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/apps/server/src/cli/workflow.ts#L434) |
| `workflow withdraw` | 待移植 | `t3go workflow withdraw [flags]` --base-dir --run --wait --reason --json | [workflow.ts L311](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/apps/server/src/cli/workflow.ts#L311) |
| `help` | 部分实现 | 按源码契约验收 | [binCli.ts L79](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/apps/server/src/binCli.ts#L79) |

## 内部 CLI

| 功能或入口 | 基线状态 | 说明 | 官方定义 |
|---|---|---|---|
| `start` | 待移植 | 上游隐藏入口 | [server.ts L69](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/apps/server/src/cli/server.ts#L69) |
| `service update` | 待移植 | 上游隐藏入口 | [service.ts L271](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/apps/server/src/cli/service.ts#L271) |
| `acp-mcp-bridge` | 待移植 | 上游隐藏入口 | [acpMcpBridge.ts L7](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/apps/server/src/cli/acpMcpBridge.ts#L7) |
| `acp-mcp-call` | 待移植 | 上游隐藏入口 | [acpMcpBridge.ts L13](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/apps/server/src/cli/acpMcpBridge.ts#L13) |
| `__service-launcher` | 待移植 | 上游隐藏入口 | [binCli.ts L105](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/apps/server/src/binCli.ts#L105) |
| `__service-preflight` | 待移植 | 上游隐藏入口 | [servicePreflight.ts L7](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/apps/server/src/cli/servicePreflight.ts#L7) |
| `__claude-history` | 待移植 | 上游隐藏入口 | [claudeHistory.ts L5](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/apps/server/src/cli/claudeHistory.ts#L5) |
| `__speech-worker` | 待移植 | 上游隐藏入口 | [speechWorker.ts L5](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/apps/server/src/cli/speechWorker.ts#L5) |
| `__ssh-helper` | 待移植 | 上游隐藏入口 | [sshHelper.ts L197](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/apps/server/src/cli/sshHelper.ts#L197) |
| `__ssh-helper pick-port` | 待移植 | 上游隐藏入口 | [sshHelper.ts L44](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/apps/server/src/cli/sshHelper.ts#L44) |
| `__ssh-helper wait-ready` | 待移植 | 上游隐藏入口 | [sshHelper.ts L86](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/apps/server/src/cli/sshHelper.ts#L86) |
| `__ssh-helper runtime-port` | 待移植 | 上游隐藏入口 | [sshHelper.ts L108](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/apps/server/src/cli/sshHelper.ts#L108) |
| `__ssh-helper keep-server` | 待移植 | 上游隐藏入口 | [sshHelper.ts L155](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/apps/server/src/cli/sshHelper.ts#L155) |
| `__ssh-helper update-remaining` | 待移植 | 上游隐藏入口 | [sshHelper.ts L169](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/apps/server/src/cli/sshHelper.ts#L169) |
| `__ssh-helper home-owned` | 待移植 | 上游隐藏入口 | [sshHelper.ts L185](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/apps/server/src/cli/sshHelper.ts#L185) |
| `__process-launcher` | 待移植 | 启动程序直接分派 | [bin.ts L56](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/apps/server/src/bin.ts#L56) |
| `__document-text` | 部分实现 | 启动程序直接分派 | [binMain.ts L11](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/apps/server/src/binMain.ts#L11) |
| `__managed-chatgpt-token` | 待移植 | 启动程序直接分派 | [binMain.ts L22](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/apps/server/src/binMain.ts#L22) |
| `__cursor-sdk-worker` | 待移植 | 启动程序直接分派 | [binMain.ts L33](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/apps/server/src/binMain.ts#L33) |

## 模型驱动

| 功能或入口 | 基线状态 | 说明 | 官方定义 |
|---|---|---|---|
| `CodexDriver` | 部分实现 | 发现、认证、运行模式、事件、取消、恢复、用量 | [builtInDrivers.ts L34](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/apps/server/src/provider/builtInDrivers.ts#L34) |
| `ClaudeDriver` | 部分实现 | 已接入 Auto 模式限制查询。会话启动、事件、取消、恢复与实际权限降级待验收 | [builtInDrivers.ts L35](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/apps/server/src/provider/builtInDrivers.ts#L35) |
| `CursorDriver` | 待移植 | 发现、认证、运行模式、事件、取消、恢复、用量 | [builtInDrivers.ts L36](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/apps/server/src/provider/builtInDrivers.ts#L36) |
| `GrokDriver` | 待移植 | 发现、认证、运行模式、事件、取消、恢复、用量 | [builtInDrivers.ts L37](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/apps/server/src/provider/builtInDrivers.ts#L37) |
| `FxDriver` | 待移植 | 发现、认证、运行模式、事件、取消、恢复、用量 | [builtInDrivers.ts L38](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/apps/server/src/provider/builtInDrivers.ts#L38) |
| `OpenCodeDriver` | 待移植 | 发现、认证、运行模式、事件、取消、恢复、用量 | [builtInDrivers.ts L39](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/apps/server/src/provider/builtInDrivers.ts#L39) |
| `AntigravityDriver` | 待移植 | 发现、认证、运行模式、事件、取消、恢复、用量 | [builtInDrivers.ts L40](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/apps/server/src/provider/builtInDrivers.ts#L40) |
| `KiroDriver` | 待移植 | 发现、认证、运行模式、事件、取消、恢复、用量 | [builtInDrivers.ts L41](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/apps/server/src/provider/builtInDrivers.ts#L41) |
| `PiDriver` | 待移植 | 发现、认证、运行模式、事件、取消、恢复、用量 | [builtInDrivers.ts L42](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/apps/server/src/provider/builtInDrivers.ts#L42) |
| `MuseDriver` | 待移植 | 发现、认证、运行模式、事件、取消、恢复、用量 | [builtInDrivers.ts L43](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/apps/server/src/provider/builtInDrivers.ts#L43) |
| `AcpRegistryDriver` | 待移植 | 发现、认证、运行模式、事件、取消、恢复、用量 | [builtInDrivers.ts L44](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/apps/server/src/provider/builtInDrivers.ts#L44) |

## 源码托管驱动

| 功能或入口 | 基线状态 | 说明 | 官方定义 |
|---|---|---|---|
| `azure-devops` | 当前范围外 | 仅记录上游定义。当前版本的代码托管集成仅支持 GitHub | [sourceControlDefinitions.ts L1](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/apps/server/src/sourceControl/sourceControlDefinitions.ts#L1) |
| `bitbucket` | 当前范围外 | 仅记录上游定义。当前版本的代码托管集成仅支持 GitHub | [sourceControlDefinitions.ts L2](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/apps/server/src/sourceControl/sourceControlDefinitions.ts#L2) |
| `cursor-origin` | 当前范围外 | 仅记录上游定义。当前版本的代码托管集成仅支持 GitHub | [sourceControlDefinitions.ts L3](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/apps/server/src/sourceControl/sourceControlDefinitions.ts#L3) |
| `forgejo` | 当前范围外 | 仅记录上游定义。当前版本的代码托管集成仅支持 GitHub | [sourceControlDefinitions.ts L5](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/apps/server/src/sourceControl/sourceControlDefinitions.ts#L5) |
| `gitcafe` | 当前范围外 | 仅记录上游定义。当前版本的代码托管集成仅支持 GitHub | [sourceControlDefinitions.ts L6](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/apps/server/src/sourceControl/sourceControlDefinitions.ts#L6) |
| `github` | 部分实现 | 已接入主机与账号发现、设备码登录、会话刷新、安装范围查询、星标读写、仓库查询、同步克隆、合并请求查询与编辑、评论与回复、解决讨论、表情回应、提交审阅、单个 PR 合并与生命周期操作、源分支更新与删除、工作流批准、堆叠 PR 合并及自动合并、显式刷新和写入后的刷新通知、本地与独立工作树检出和分支 PR 状态 | [sourceControlDefinitions.ts L7](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/apps/server/src/sourceControl/sourceControlDefinitions.ts#L7) |
| `gitlab` | 当前范围外 | 仅记录上游定义。当前版本的代码托管集成仅支持 GitHub | [sourceControlDefinitions.ts L8](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/apps/server/src/sourceControl/sourceControlDefinitions.ts#L8) |
| `tanstack-source` | 当前范围外 | 仅记录上游定义。当前版本的代码托管集成仅支持 GitHub | [sourceControlDefinitions.ts L9](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/apps/server/src/sourceControl/sourceControlDefinitions.ts#L9) |

## 数据库迁移

| 功能或入口 | 基线状态 | 说明 | 官方定义 |
|---|---|---|---|
| `1 OrchestrationEvents` | 部分实现 | 已接入 Go 升级路径，历史数据对照见兼容性验收记录 | [Migrations.ts L135](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/apps/server/src/persistence/Migrations.ts#L135) |
| `2 OrchestrationCommandReceipts` | 部分实现 | 已接入 Go 升级路径，历史数据对照见兼容性验收记录 | [Migrations.ts L136](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/apps/server/src/persistence/Migrations.ts#L136) |
| `3 CheckpointDiffBlobs` | 部分实现 | 已接入 Go 升级路径，历史数据对照见兼容性验收记录 | [Migrations.ts L137](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/apps/server/src/persistence/Migrations.ts#L137) |
| `4 ProviderSessionRuntime` | 部分实现 | 已接入 Go 升级路径，历史数据对照见兼容性验收记录 | [Migrations.ts L138](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/apps/server/src/persistence/Migrations.ts#L138) |
| `5 Projections` | 部分实现 | 已接入 Go 升级路径，历史数据对照见兼容性验收记录 | [Migrations.ts L139](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/apps/server/src/persistence/Migrations.ts#L139) |
| `6 ProjectionThreadSessionRuntimeModeColumns` | 部分实现 | 已接入 Go 升级路径，历史数据对照见兼容性验收记录 | [Migrations.ts L140](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/apps/server/src/persistence/Migrations.ts#L140) |
| `7 ProjectionThreadMessageAttachments` | 部分实现 | 已接入 Go 升级路径，历史数据对照见兼容性验收记录 | [Migrations.ts L141](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/apps/server/src/persistence/Migrations.ts#L141) |
| `8 ProjectionThreadActivitySequence` | 部分实现 | 已接入 Go 升级路径，历史数据对照见兼容性验收记录 | [Migrations.ts L142](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/apps/server/src/persistence/Migrations.ts#L142) |
| `9 ProviderSessionRuntimeMode` | 部分实现 | 已接入 Go 升级路径，历史数据对照见兼容性验收记录 | [Migrations.ts L143](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/apps/server/src/persistence/Migrations.ts#L143) |
| `10 ProjectionThreadsRuntimeMode` | 部分实现 | 已接入 Go 升级路径，历史数据对照见兼容性验收记录 | [Migrations.ts L144](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/apps/server/src/persistence/Migrations.ts#L144) |
| `11 OrchestrationThreadCreatedRuntimeMode` | 部分实现 | 已接入 Go 升级路径，历史数据对照见兼容性验收记录 | [Migrations.ts L145](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/apps/server/src/persistence/Migrations.ts#L145) |
| `12 ProjectionThreadsInteractionMode` | 部分实现 | 已接入 Go 升级路径，历史数据对照见兼容性验收记录 | [Migrations.ts L146](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/apps/server/src/persistence/Migrations.ts#L146) |
| `13 ProjectionThreadProposedPlans` | 部分实现 | 已接入 Go 升级路径，历史数据对照见兼容性验收记录 | [Migrations.ts L147](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/apps/server/src/persistence/Migrations.ts#L147) |
| `14 ProjectionThreadProposedPlanImplementation` | 部分实现 | 已接入 Go 升级路径，历史数据对照见兼容性验收记录 | [Migrations.ts L148](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/apps/server/src/persistence/Migrations.ts#L148) |
| `15 ProjectionTurnsSourceProposedPlan` | 部分实现 | 已接入 Go 升级路径，历史数据对照见兼容性验收记录 | [Migrations.ts L149](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/apps/server/src/persistence/Migrations.ts#L149) |
| `16 CanonicalizeModelSelections` | 部分实现 | 已接入 Go 升级路径，历史数据对照见兼容性验收记录 | [Migrations.ts L150](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/apps/server/src/persistence/Migrations.ts#L150) |
| `17 ProjectionThreadsArchivedAt` | 部分实现 | 已接入 Go 升级路径，历史数据对照见兼容性验收记录 | [Migrations.ts L151](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/apps/server/src/persistence/Migrations.ts#L151) |
| `18 ProjectionThreadsArchivedAtIndex` | 部分实现 | 已接入 Go 升级路径，历史数据对照见兼容性验收记录 | [Migrations.ts L152](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/apps/server/src/persistence/Migrations.ts#L152) |
| `19 ProjectionSnapshotLookupIndexes` | 部分实现 | 已接入 Go 升级路径，历史数据对照见兼容性验收记录 | [Migrations.ts L153](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/apps/server/src/persistence/Migrations.ts#L153) |
| `20 AuthAccessManagement` | 部分实现 | 已接入 Go 升级路径，历史数据对照见兼容性验收记录 | [Migrations.ts L154](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/apps/server/src/persistence/Migrations.ts#L154) |
| `21 AuthSessionClientMetadata` | 部分实现 | 已接入 Go 升级路径，历史数据对照见兼容性验收记录 | [Migrations.ts L155](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/apps/server/src/persistence/Migrations.ts#L155) |
| `22 AuthSessionLastConnectedAt` | 部分实现 | 已接入 Go 升级路径，历史数据对照见兼容性验收记录 | [Migrations.ts L156](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/apps/server/src/persistence/Migrations.ts#L156) |
| `23 ProjectionThreadShellSummary` | 部分实现 | 已接入 Go 升级路径，历史数据对照见兼容性验收记录 | [Migrations.ts L157](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/apps/server/src/persistence/Migrations.ts#L157) |
| `24 BackfillProjectionThreadShellSummary` | 部分实现 | 已接入 Go 升级路径，历史数据对照见兼容性验收记录 | [Migrations.ts L158](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/apps/server/src/persistence/Migrations.ts#L158) |
| `25 CleanupInvalidProjectionPendingApprovals` | 部分实现 | 已接入 Go 升级路径，历史数据对照见兼容性验收记录 | [Migrations.ts L159](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/apps/server/src/persistence/Migrations.ts#L159) |
| `26 CanonicalizeModelSelectionOptions` | 部分实现 | 已接入 Go 升级路径，历史数据对照见兼容性验收记录 | [Migrations.ts L160](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/apps/server/src/persistence/Migrations.ts#L160) |
| `27 ProviderSessionRuntimeInstanceId` | 部分实现 | 已接入 Go 升级路径，历史数据对照见兼容性验收记录 | [Migrations.ts L161](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/apps/server/src/persistence/Migrations.ts#L161) |
| `28 ProjectionThreadSessionInstanceId` | 部分实现 | 已接入 Go 升级路径，历史数据对照见兼容性验收记录 | [Migrations.ts L162](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/apps/server/src/persistence/Migrations.ts#L162) |
| `29 ProjectionThreadDetailOrderingIndexes` | 部分实现 | 已接入 Go 升级路径，历史数据对照见兼容性验收记录 | [Migrations.ts L163](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/apps/server/src/persistence/Migrations.ts#L163) |
| `30 ProjectionThreadShellArchiveIndexes` | 部分实现 | 已接入 Go 升级路径，历史数据对照见兼容性验收记录 | [Migrations.ts L164](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/apps/server/src/persistence/Migrations.ts#L164) |
| `31 AuthAuthorizationScopes` | 部分实现 | 已接入 Go 升级路径，历史数据对照见兼容性验收记录 | [Migrations.ts L165](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/apps/server/src/persistence/Migrations.ts#L165) |
| `32 AuthPairingProofKeyThumbprint` | 部分实现 | 已接入 Go 升级路径，历史数据对照见兼容性验收记录 | [Migrations.ts L166](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/apps/server/src/persistence/Migrations.ts#L166) |
| `33 ProjectionThreadsSettled` | 部分实现 | 已接入 Go 升级路径，历史数据对照见兼容性验收记录 | [Migrations.ts L167](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/apps/server/src/persistence/Migrations.ts#L167) |
| `34 ProjectionThreadsSnoozed` | 部分实现 | 已接入 Go 升级路径，历史数据对照见兼容性验收记录 | [Migrations.ts L168](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/apps/server/src/persistence/Migrations.ts#L168) |
| `35 ProjectionThreadTitleRegeneration` | 部分实现 | 已接入 Go 升级路径，历史数据对照见兼容性验收记录 | [Migrations.ts L169](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/apps/server/src/persistence/Migrations.ts#L169) |
| `36 ProjectionThreadsPinned` | 部分实现 | 已接入 Go 升级路径，历史数据对照见兼容性验收记录 | [Migrations.ts L170](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/apps/server/src/persistence/Migrations.ts#L170) |
| `37 ProjectionTurnsKeysetIndex` | 部分实现 | 已接入 Go 升级路径，历史数据对照见兼容性验收记录 | [Migrations.ts L171](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/apps/server/src/persistence/Migrations.ts#L171) |
| `38 ProjectionThreadsPinOrderKey` | 部分实现 | 已接入 Go 升级路径，历史数据对照见兼容性验收记录 | [Migrations.ts L172](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/apps/server/src/persistence/Migrations.ts#L172) |
| `39 ProjectionProjectsDefaultThreadEnvMode` | 部分实现 | 已接入 Go 升级路径，历史数据对照见兼容性验收记录 | [Migrations.ts L173](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/apps/server/src/persistence/Migrations.ts#L173) |
| `40 ProjectionProjectFaviconPath` | 部分实现 | 已接入 Go 升级路径，历史数据对照见兼容性验收记录 | [Migrations.ts L174](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/apps/server/src/persistence/Migrations.ts#L174) |
| `41 AuthSessionClientConnection` | 部分实现 | 已接入 Go 升级路径，历史数据对照见兼容性验收记录 | [Migrations.ts L175](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/apps/server/src/persistence/Migrations.ts#L175) |
| `42 ProjectionThreadLinkedPullRequest` | 部分实现 | 已接入 Go 升级路径，历史数据对照见兼容性验收记录 | [Migrations.ts L176](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/apps/server/src/persistence/Migrations.ts#L176) |
| `43 ProjectionThreadsUnsettledAt` | 部分实现 | 已接入 Go 升级路径，历史数据对照见兼容性验收记录 | [Migrations.ts L177](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/apps/server/src/persistence/Migrations.ts#L177) |
| `44 ClearAutomaticProjectModelDefaults` | 部分实现 | 已接入 Go 升级路径，历史数据对照见兼容性验收记录 | [Migrations.ts L178](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/apps/server/src/persistence/Migrations.ts#L178) |
| `45 ProjectionProjectsAutoPull` | 部分实现 | 已接入 Go 升级路径，历史数据对照见兼容性验收记录 | [Migrations.ts L179](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/apps/server/src/persistence/Migrations.ts#L179) |
| `46 RepairAutomaticSettlementTimestamps` | 部分实现 | 已接入 Go 升级路径，历史数据对照见兼容性验收记录 | [Migrations.ts L180](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/apps/server/src/persistence/Migrations.ts#L180) |
| `47 ProjectionProjectIcon` | 部分实现 | 已接入 Go 升级路径，历史数据对照见兼容性验收记录 | [Migrations.ts L181](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/apps/server/src/persistence/Migrations.ts#L181) |
| `48 ProjectionThreadBranchPullRequest` | 部分实现 | 已接入 Go 升级路径，历史数据对照见兼容性验收记录 | [Migrations.ts L182](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/apps/server/src/persistence/Migrations.ts#L182) |
| `49 ProjectionThreadsActiveOrderKey` | 部分实现 | 已接入 Go 升级路径，历史数据对照见兼容性验收记录 | [Migrations.ts L183](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/apps/server/src/persistence/Migrations.ts#L183) |
| `50 ProjectionThreadPullRequests` | 部分实现 | 已接入 Go 升级路径，历史数据对照见兼容性验收记录 | [Migrations.ts L184](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/apps/server/src/persistence/Migrations.ts#L184) |
| `51 ProjectionThreadMessageContext` | 部分实现 | 已接入 Go 升级路径，历史数据对照见兼容性验收记录 | [Migrations.ts L185](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/apps/server/src/persistence/Migrations.ts#L185) |
| `52 ProjectionThreadTitleState` | 部分实现 | 已接入 Go 升级路径，历史数据对照见兼容性验收记录 | [Migrations.ts L186](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/apps/server/src/persistence/Migrations.ts#L186) |
| `53 PullRequestFilesViewed` | 部分实现 | 已接入 Go 升级路径，历史数据对照见兼容性验收记录 | [Migrations.ts L187](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/apps/server/src/persistence/Migrations.ts#L187) |
| `54 ProjectionThreadsAutoSettleDisabledAt` | 部分实现 | 已接入 Go 升级路径，历史数据对照见兼容性验收记录 | [Migrations.ts L188](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/apps/server/src/persistence/Migrations.ts#L188) |
| `55 OrchestrationV2` | 部分实现 | 已接入 Go 升级路径，历史数据对照见兼容性验收记录 | [Migrations.ts L190](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/apps/server/src/persistence/Migrations.ts#L190) |
| `56 RemoveRedundantProjectionIndexes` | 部分实现 | 已接入 Go 升级路径，历史数据对照见兼容性验收记录 | [Migrations.ts L191](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/apps/server/src/persistence/Migrations.ts#L191) |
| `57 ScheduledTaskWebhooks` | 部分实现 | 已接入 Go 升级路径，历史数据对照见兼容性验收记录 | [Migrations.ts L192](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/apps/server/src/persistence/Migrations.ts#L192) |
| `58 WebhookRelayDeliveries` | 部分实现 | 已接入 Go 升级路径，历史数据对照见兼容性验收记录 | [Migrations.ts L193](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/apps/server/src/persistence/Migrations.ts#L193) |
| `59 McpAppModelContext` | 部分实现 | 已接入 Go 升级路径，历史数据对照见兼容性验收记录 | [Migrations.ts L194](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/apps/server/src/persistence/Migrations.ts#L194) |
| `60 ThreadSnapshotWindowIndexes` | 部分实现 | 已接入 Go 升级路径，历史数据对照见兼容性验收记录 | [Migrations.ts L195](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/apps/server/src/persistence/Migrations.ts#L195) |
| `61 PullRequestReviewGuides` | 部分实现 | 已接入 Go 升级路径，历史数据对照见兼容性验收记录 | [Migrations.ts L196](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/apps/server/src/persistence/Migrations.ts#L196) |
| `62 ThreadFailureLookupIndex` | 部分实现 | 已接入 Go 升级路径，历史数据对照见兼容性验收记录 | [Migrations.ts L197](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/apps/server/src/persistence/Migrations.ts#L197) |
| `63 DropUnusedV1Projections` | 部分实现 | 已接入 Go 升级路径，历史数据对照见兼容性验收记录 | [Migrations.ts L198](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/apps/server/src/persistence/Migrations.ts#L198) |
| `64 CanonicalizeThreadPullRequestLinks` | 部分实现 | 已接入 Go 升级路径，历史数据对照见兼容性验收记录 | [Migrations.ts L199](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/apps/server/src/persistence/Migrations.ts#L199) |
| `65 CodexUsageNativeTurnIndex` | 部分实现 | 已接入 Go 升级路径，历史数据对照见兼容性验收记录 | [Migrations.ts L200](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/apps/server/src/persistence/Migrations.ts#L200) |
| `66 RepairClientSettlementTimestamps` | 部分实现 | 已接入 Go 升级路径，历史数据对照见兼容性验收记录 | [Migrations.ts L201](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/apps/server/src/persistence/Migrations.ts#L201) |
| `67 WebhookDedupe` | 部分实现 | 已接入 Go 升级路径，历史数据对照见兼容性验收记录 | [Migrations.ts L202](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/apps/server/src/persistence/Migrations.ts#L202) |
| `68 ShellStopRequestIndex` | 部分实现 | 已接入 Go 升级路径，历史数据对照见兼容性验收记录 | [Migrations.ts L203](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/apps/server/src/persistence/Migrations.ts#L203) |
| `69 ThreadMessageSearch` | 部分实现 | 已接入 Go 升级路径，历史数据对照见兼容性验收记录 | [Migrations.ts L204](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/apps/server/src/persistence/Migrations.ts#L204) |
| `70 PeerLinks` | 部分实现 | 已接入 Go 升级路径，历史数据对照见兼容性验收记录 | [Migrations.ts L205](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/apps/server/src/persistence/Migrations.ts#L205) |
| `71 PeerLinkFence` | 部分实现 | 已接入 Go 升级路径，历史数据对照见兼容性验收记录 | [Migrations.ts L206](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/apps/server/src/persistence/Migrations.ts#L206) |
| `72 WaitingLinkRequestIndex` | 部分实现 | 已接入 Go 升级路径，历史数据对照见兼容性验收记录 | [Migrations.ts L207](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/apps/server/src/persistence/Migrations.ts#L207) |
| `73 ActiveTurnItemIndexes` | 部分实现 | 已接入 Go 升级路径，历史数据对照见兼容性验收记录 | [Migrations.ts L208](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/apps/server/src/persistence/Migrations.ts#L208) |
| `74 ExcludeAttachmentPlaceholdersFromSearch` | 部分实现 | 已接入 Go 升级路径，历史数据对照见兼容性验收记录 | [Migrations.ts L209](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/apps/server/src/persistence/Migrations.ts#L209) |
| `75 SubagentDeliveryState` | 部分实现 | 已接入 Go 升级路径，历史数据对照见兼容性验收记录 | [Migrations.ts L210](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/apps/server/src/persistence/Migrations.ts#L210) |
| `76 ProjectionProjectsPinArchive` | 部分实现 | 已接入 Go 升级路径，历史数据对照见兼容性验收记录 | [Migrations.ts L211](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/apps/server/src/persistence/Migrations.ts#L211) |
| `77 RepairBooleanSettledOverride` | 部分实现 | 已接入 Go 升级路径，历史数据对照见兼容性验收记录 | [Migrations.ts L212](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/apps/server/src/persistence/Migrations.ts#L212) |
| `78 DropOrchestrationEventCorrelationIndex` | 部分实现 | 已接入 Go 升级路径，历史数据对照见兼容性验收记录 | [Migrations.ts L213](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/apps/server/src/persistence/Migrations.ts#L213) |
| `79 DelegatedRecoveryIndexes` | 部分实现 | 已接入 Go 升级路径，历史数据对照见兼容性验收记录 | [Migrations.ts L214](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/apps/server/src/persistence/Migrations.ts#L214) |
| `80 ScheduledTaskThreadMode` | 部分实现 | 已接入 Go 升级路径，历史数据对照见兼容性验收记录 | [Migrations.ts L215](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/apps/server/src/persistence/Migrations.ts#L215) |
| `81 ProjectionMessageSearchText` | 部分实现 | 已接入 Go 升级路径，历史数据对照见兼容性验收记录 | [Migrations.ts L216](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/apps/server/src/persistence/Migrations.ts#L216) |
| `82 TurnItemConversationIndex` | 部分实现 | 已接入 Go 升级路径，历史数据对照见兼容性验收记录 | [Migrations.ts L217](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/apps/server/src/persistence/Migrations.ts#L217) |
| `83 CommandReadIndexes` | 部分实现 | 已接入 Go 升级路径，历史数据对照见兼容性验收记录 | [Migrations.ts L218](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/apps/server/src/persistence/Migrations.ts#L218) |
| `84 LastExecutedRunIndex` | 部分实现 | 已接入 Go 升级路径，历史数据对照见兼容性验收记录 | [Migrations.ts L219](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/apps/server/src/persistence/Migrations.ts#L219) |
| `85 TurnItemCounts` | 部分实现 | 已接入 Go 升级路径，历史数据对照见兼容性验收记录 | [Migrations.ts L220](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/apps/server/src/persistence/Migrations.ts#L220) |
| `86 QueuedTurnInputIndex` | 部分实现 | 已接入 Go 升级路径，历史数据对照见兼容性验收记录 | [Migrations.ts L221](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/apps/server/src/persistence/Migrations.ts#L221) |
| `87 ProjectionProjectsCustomTitle` | 部分实现 | 已接入 Go 升级路径，历史数据对照见兼容性验收记录 | [Migrations.ts L222](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/apps/server/src/persistence/Migrations.ts#L222) |
| `88 TurnItemTypeStatusIndex` | 部分实现 | 已接入 Go 升级路径，历史数据对照见兼容性验收记录 | [Migrations.ts L223](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/apps/server/src/persistence/Migrations.ts#L223) |
| `89 ShellThreadReadIndexes` | 部分实现 | 已接入 Go 升级路径，历史数据对照见兼容性验收记录 | [Migrations.ts L224](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/apps/server/src/persistence/Migrations.ts#L224) |
| `90 AuthConnectDevices` | 部分实现 | 已接入 Go 升级路径，历史数据对照见兼容性验收记录 | [Migrations.ts L225](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/apps/server/src/persistence/Migrations.ts#L225) |
| `91 AuthConnectDeniedRequests` | 部分实现 | 已接入 Go 升级路径，历史数据对照见兼容性验收记录 | [Migrations.ts L226](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/apps/server/src/persistence/Migrations.ts#L226) |
| `92 QueuedTurnInputIndexJsonValid` | 部分实现 | 已接入 Go 升级路径，历史数据对照见兼容性验收记录 | [Migrations.ts L227](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/apps/server/src/persistence/Migrations.ts#L227) |
| `93 ProviderTurnAttemptIndex` | 部分实现 | 已接入 Go 升级路径，历史数据对照见兼容性验收记录 | [Migrations.ts L228](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/apps/server/src/persistence/Migrations.ts#L228) |
| `94 TurnItemMessageOrdinalIndex` | 部分实现 | 已接入 Go 升级路径，历史数据对照见兼容性验收记录 | [Migrations.ts L229](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/apps/server/src/persistence/Migrations.ts#L229) |
| `95 TurnItemInlineWorkOutput` | 部分实现 | 已接入 Go 升级路径，历史数据对照见兼容性验收记录 | [Migrations.ts L230](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/apps/server/src/persistence/Migrations.ts#L230) |
| `96 RepairStaleTitleRegeneration` | 部分实现 | 已接入 Go 升级路径，历史数据对照见兼容性验收记录 | [Migrations.ts L231](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/apps/server/src/persistence/Migrations.ts#L231) |
| `97 IssueTrackerBindings` | 部分实现 | 已接入 Go 升级路径，历史数据对照见兼容性验收记录 | [Migrations.ts L232](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/apps/server/src/persistence/Migrations.ts#L232) |
| `98 ActiveShellIndexIndexes` | 部分实现 | 已接入 Go 升级路径，历史数据对照见兼容性验收记录 | [Migrations.ts L233](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/apps/server/src/persistence/Migrations.ts#L233) |
| `99 BackgroundRecoveryIndexes` | 部分实现 | 已接入 Go 升级路径，历史数据对照见兼容性验收记录 | [Migrations.ts L234](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/apps/server/src/persistence/Migrations.ts#L234) |
| `100 TurnStartReadIndexes` | 部分实现 | 已接入 Go 升级路径，历史数据对照见兼容性验收记录 | [Migrations.ts L235](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/apps/server/src/persistence/Migrations.ts#L235) |
| `101 DelegatedTaskReadIndexes` | 部分实现 | 已接入 Go 升级路径，历史数据对照见兼容性验收记录 | [Migrations.ts L236](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/apps/server/src/persistence/Migrations.ts#L236) |
| `102 ThreadItemCounts` | 部分实现 | 已接入 Go 升级路径，历史数据对照见兼容性验收记录 | [Migrations.ts L237](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/apps/server/src/persistence/Migrations.ts#L237) |
| `103 IssueTrackerAdditionalScopes` | 部分实现 | 已接入 Go 升级路径，历史数据对照见兼容性验收记录 | [Migrations.ts L238](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/apps/server/src/persistence/Migrations.ts#L238) |
| `104 ProjectionProjectsTrackedFolders` | 部分实现 | 已接入 Go 升级路径，历史数据对照见兼容性验收记录 | [Migrations.ts L239](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/apps/server/src/persistence/Migrations.ts#L239) |
| `105 TaskFolders` | 部分实现 | 已接入 Go 升级路径，历史数据对照见兼容性验收记录 | [Migrations.ts L240](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/apps/server/src/persistence/Migrations.ts#L240) |
| `106 WorktreePathKeyIndex` | 部分实现 | 已接入 Go 升级路径，历史数据对照见兼容性验收记录 | [Migrations.ts L241](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/apps/server/src/persistence/Migrations.ts#L241) |
| `107 DeferredSlashCommandIndex` | 部分实现 | 已接入 Go 升级路径，历史数据对照见兼容性验收记录 | [Migrations.ts L242](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/apps/server/src/persistence/Migrations.ts#L242) |
| `108 AgentFeedback` | 部分实现 | 已接入 Go 升级路径，历史数据对照见兼容性验收记录 | [Migrations.ts L243](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/apps/server/src/persistence/Migrations.ts#L243) |
| `109 IssueTrackerAccounts` | 部分实现 | 已接入 Go 升级路径，历史数据对照见兼容性验收记录 | [Migrations.ts L244](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/apps/server/src/persistence/Migrations.ts#L244) |
| `110 Workflows` | 部分实现 | 已接入 Go 升级路径，历史数据对照见兼容性验收记录 | [Migrations.ts L245](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/apps/server/src/persistence/Migrations.ts#L245) |
| `111 SupersededRunAttemptIndex` | 部分实现 | 已接入 Go 升级路径，历史数据对照见兼容性验收记录 | [Migrations.ts L246](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/apps/server/src/persistence/Migrations.ts#L246) |
| `112 LayoutCommandApprovals` | 部分实现 | 已接入 Go 升级路径，历史数据对照见兼容性验收记录 | [Migrations.ts L247](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/apps/server/src/persistence/Migrations.ts#L247) |
| `113 WorkflowSkippedRuns` | 部分实现 | 已接入 Go 升级路径，历史数据对照见兼容性验收记录 | [Migrations.ts L248](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/apps/server/src/persistence/Migrations.ts#L248) |
| `114 WorkflowRunIndexes` | 部分实现 | 已接入 Go 升级路径，历史数据对照见兼容性验收记录 | [Migrations.ts L249](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/apps/server/src/persistence/Migrations.ts#L249) |
| `115 WorkflowRunTags` | 部分实现 | 已接入 Go 升级路径，历史数据对照见兼容性验收记录 | [Migrations.ts L250](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/apps/server/src/persistence/Migrations.ts#L250) |
| `116 ForkHistoryMembership` | 部分实现 | 已接入 Go 升级路径，历史数据对照见兼容性验收记录 | [Migrations.ts L251](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/apps/server/src/persistence/Migrations.ts#L251) |
| `117 WorkflowMailSender` | 部分实现 | 已接入 Go 升级路径，历史数据对照见兼容性验收记录 | [Migrations.ts L252](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/apps/server/src/persistence/Migrations.ts#L252) |
| `118 WorkflowPools` | 部分实现 | 已接入 Go 升级路径，历史数据对照见兼容性验收记录 | [Migrations.ts L253](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/apps/server/src/persistence/Migrations.ts#L253) |
| `119 WorkflowRunSubject` | 部分实现 | 已接入 Go 升级路径，历史数据对照见兼容性验收记录 | [Migrations.ts L254](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/apps/server/src/persistence/Migrations.ts#L254) |

## 服务器运行模块

| 功能或入口 | 基线状态 | 说明 | 官方定义 |
|---|---|---|---|
| `(服务器根目录)` | 见功能分组 | 48 个实现文件，27 个上游测试文件。例：attachmentPaths、attachmentStore、bin、binCli、binMain | [源码目录](https://github.com/pingdotgg/t3code/tree/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/apps/server/src) |
| `assets` | 见功能分组 | 8 个实现文件，4 个上游测试文件。例：AssetAccess、AssetSigner、AttachmentUpload、MediaFile、NativeAppIconResolver | [源码目录](https://github.com/pingdotgg/t3code/tree/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/apps/server/src/assets) |
| `auth` | 见功能分组 | 16 个实现文件，12 个上游测试文件。例：EnvironmentAuth、EnvironmentAuthPolicy、McpOAuth、PairingGrantStore、PayloadSigner | [源码目录](https://github.com/pingdotgg/t3code/tree/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/apps/server/src/auth) |
| `background` | 见功能分组 | 3 个实现文件，3 个上游测试文件。例：BackgroundPolicy、HostPowerMonitor、KeepAwake | [源码目录](https://github.com/pingdotgg/t3code/tree/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/apps/server/src/background) |
| `checkpointing` | 见功能分组 | 4 个实现文件，3 个上游测试文件。例：CheckpointDiffQuery、CheckpointStore、Diffs、Errors | [源码目录](https://github.com/pingdotgg/t3code/tree/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/apps/server/src/checkpointing) |
| `cli` | 见功能分组 | 35 个实现文件，26 个上游测试文件。例：acpMcpBridge、app、auth、authScopes、automaticPort | [源码目录](https://github.com/pingdotgg/t3code/tree/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/apps/server/src/cli) |
| `cloud` | 见功能分组 | 27 个实现文件，24 个上游测试文件。例：CliState、CliTokenManager、CloudLink、ConnectReachability、ManagedEndpointRuntime | [源码目录](https://github.com/pingdotgg/t3code/tree/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/apps/server/src/cloud) |
| `desktopUpdate` | 见功能分组 | 2 个实现文件，2 个上游测试文件。例：DesktopAppUpdate、DesktopUpdateMarker | [源码目录](https://github.com/pingdotgg/t3code/tree/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/apps/server/src/desktopUpdate) |
| `device` | 见功能分组 | 20 个实现文件，17 个上游测试文件。例：AgentDeviceShim、AgentDeviceTarget、DeviceActions、DeviceHost、DeviceHubOperations | [源码目录](https://github.com/pingdotgg/t3code/tree/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/apps/server/src/device) |
| `diagnostics` | 见功能分组 | 3 个实现文件，2 个上游测试文件。例：ProcessDiagnostics、ProcessResourceMonitor、TraceDiagnostics | [源码目录](https://github.com/pingdotgg/t3code/tree/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/apps/server/src/diagnostics) |
| `environment` | 见功能分组 | 6 个实现文件，5 个上游测试文件。例：DirectEndpoints、RemoteOpenTargets、ServerEnvironment、ServerEnvironmentLabel、ServerEnvironmentMachine | [源码目录](https://github.com/pingdotgg/t3code/tree/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/apps/server/src/environment) |
| `feedback` | 见功能分组 | 6 个实现文件，2 个上游测试文件。例：FeedbackList、FeedbackReport、FeedbackService、FeedbackStore、FeedbackTrace | [源码目录](https://github.com/pingdotgg/t3code/tree/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/apps/server/src/feedback) |
| `git` | 见功能分组 | 7 个实现文件，4 个上游测试文件。例：GitManager、GitWorkflowService、detachStackFrame、linkCreatedPullRequest、refreshPushedPullRequests | [源码目录](https://github.com/pingdotgg/t3code/tree/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/apps/server/src/git) |
| `guest` | 见功能分组 | 4 个实现文件，4 个上游测试文件。例：GuestShareService、guestAttachments、guestView、http | [源码目录](https://github.com/pingdotgg/t3code/tree/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/apps/server/src/guest) |
| `htmlRender` | 见功能分组 | 3 个实现文件，2 个上游测试文件。例：HtmlRender、headlessChrome、publicProxy | [源码目录](https://github.com/pingdotgg/t3code/tree/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/apps/server/src/htmlRender) |
| `issue` | 见功能分组 | 5 个实现文件，3 个上游测试文件。例：IssueService、IssueTrackerConnections、IssueTrackerHostLive、IssueTrackerRegistry、linkedThreads | [源码目录](https://github.com/pingdotgg/t3code/tree/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/apps/server/src/issue) |
| `mcp` | 见功能分组 | 51 个实现文件，33 个上游测试文件。例：AcpMcpStdioBridge、McpClientInput、McpHttpServer、McpInvocationContext、McpSessionRegistry | [源码目录](https://github.com/pingdotgg/t3code/tree/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/apps/server/src/mcp) |
| `mcpApps` | 见功能分组 | 4 个实现文件，2 个上游测试文件。例：McpAppModelContext、McpAppRequests、McpAppSnapshot、McpSignIn | [源码目录](https://github.com/pingdotgg/t3code/tree/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/apps/server/src/mcpApps) |
| `milestones` | 见功能分组 | 3 个实现文件，3 个上游测试文件。例：MilestoneEvents、MilestoneHub、OrchestrationMilestones | [源码目录](https://github.com/pingdotgg/t3code/tree/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/apps/server/src/milestones) |
| `observability` | 见功能分组 | 11 个实现文件，7 个上游测试文件。例：Attributes、BrowserTraceCollector、DefectReporter、EventLoopMonitor、HeapAttribution | [源码目录](https://github.com/pingdotgg/t3code/tree/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/apps/server/src/observability) |
| `orchestration-v2` | 见功能分组 | 97 个实现文件，129 个上游测试文件。例：AntigravityAdapterV2、ClaudeAdapterV2、ClaudeTaskOutputTail、CodexAdapterV2、ProviderTextDeltaCoalescer | [源码目录](https://github.com/pingdotgg/t3code/tree/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/apps/server/src/orchestration-v2) |
| `peer` | 见功能分组 | 9 个实现文件，7 个上游测试文件。例：PeerClientPairing、PeerForwarding、PeerLinkRequests、PeerLinks、PeerMcpClient | [源码目录](https://github.com/pingdotgg/t3code/tree/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/apps/server/src/peer) |
| `persistence` | 见功能分组 | 149 个实现文件，39 个上游测试文件。例：AuthConnectDevices、AuthPairingLinks、AuthSessions、DatabaseMaintenance、DatabaseMigrationProgress | [源码目录](https://github.com/pingdotgg/t3code/tree/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/apps/server/src/persistence) |
| `policy` | 见功能分组 | 6 个实现文件，3 个上游测试文件。例：ManagedPolicy、managedLimits、managedProviders、managedSettings、managedUpdates | [源码目录](https://github.com/pingdotgg/t3code/tree/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/apps/server/src/policy) |
| `preview` | 见功能分组 | 13 个实现文件，12 个上游测试文件。例：DesktopBrowserChannel、Manager、PdfDocumentNavigation、PortScanner、PreviewAgentActivity | [源码目录](https://github.com/pingdotgg/t3code/tree/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/apps/server/src/preview) |
| `process` | 见功能分组 | 9 个实现文件，6 个上游测试文件。例：NonBlockingSpawner、ProcessLauncher、SpawnWorker、agentScope、externalLauncher | [源码目录](https://github.com/pingdotgg/t3code/tree/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/apps/server/src/process) |
| `project` | 见功能分组 | 18 个实现文件，15 个上游测试文件。例：AgentSessionImporter、AgentSessionJson、AgentSessionScanner、ManagedProjectFolders、ProjectCloneTracker | [源码目录](https://github.com/pingdotgg/t3code/tree/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/apps/server/src/project) |
| `provider` | 见功能分组 | 86 个实现文件，66 个上游测试文件。例：AcpRegistrySessions、AntigravityAuth、AntigravityInstallation、AntigravityProvider、ClaudeCodeModelRoutes | [源码目录](https://github.com/pingdotgg/t3code/tree/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/apps/server/src/provider) |
| `pullRequest` | 见功能分组 | 14 个实现文件，8 个上游测试文件。例：PullRequestProviderRegistry、PullRequestReadCache、PullRequestReviewGuideService、PullRequestService、PullRequestWatchService | [源码目录](https://github.com/pingdotgg/t3code/tree/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/apps/server/src/pullRequest) |
| `relay` | 见功能分组 | 3 个实现文件，1 个上游测试文件。例：AgentAwarenessRelay、HeldHooksWaker、relayEnvironmentClient | [源码目录](https://github.com/pingdotgg/t3code/tree/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/apps/server/src/relay) |
| `resourceTelemetry` | 见功能分组 | 9 个实现文件，8 个上游测试文件。例：DesktopTelemetryReceiver、HostResources、Model、NativeTelemetryClient、ProcessGroupMetrics | [源码目录](https://github.com/pingdotgg/t3code/tree/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/apps/server/src/resourceTelemetry) |
| `review` | 见功能分组 | 1 个实现文件，1 个上游测试文件。例：ReviewService | [源码目录](https://github.com/pingdotgg/t3code/tree/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/apps/server/src/review) |
| `scheduledTasks` | 见功能分组 | 9 个实现文件，9 个上游测试文件。例：RelayDeliveryProof、Schedule、ScheduledTaskService、webhookDedupe、webhookFilter | [源码目录](https://github.com/pingdotgg/t3code/tree/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/apps/server/src/scheduledTasks) |
| `scheduling` | 见功能分组 | 2 个实现文件，1 个上游测试文件。例：DueHint、Scheduler | [源码目录](https://github.com/pingdotgg/t3code/tree/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/apps/server/src/scheduling) |
| `secrets` | 见功能分组 | 5 个实现文件，3 个上游测试文件。例：SecretCheck、SecretRequests、SecretResolver、secretProviderDefinitions、settingsSecretValue | [源码目录](https://github.com/pingdotgg/t3code/tree/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/apps/server/src/secrets) |
| `sourceControl` | 见功能分组 | 9 个实现文件，5 个上游测试文件。例：ServerSourceControlHost、SourceControlDiscovery、SourceControlProviderRegistry、SourceControlRepositoryService、SourceControlSignIn | [源码目录](https://github.com/pingdotgg/t3code/tree/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/apps/server/src/sourceControl) |
| `speech` | 见功能分组 | 14 个实现文件，10 个上游测试文件。例：CloudSpeech、SpeechModelStore、SpeechService、audio、customWords | [源码目录](https://github.com/pingdotgg/t3code/tree/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/apps/server/src/speech) |
| `telemetry` | 见功能分组 | 6 个实现文件，5 个上游测试文件。例：AnalyticsService、DelegatedTaskAnalytics、FeatureUsage、Identify、ProviderDimensions | [源码目录](https://github.com/pingdotgg/t3code/tree/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/apps/server/src/telemetry) |
| `terminal` | 见功能分组 | 3 个实现文件，7 个上游测试文件。例：Manager、NodePtyAdapter、OutputProtocol | [源码目录](https://github.com/pingdotgg/t3code/tree/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/apps/server/src/terminal) |
| `textGeneration` | 见功能分组 | 10 个实现文件，8 个上游测试文件。例：AntigravityTextGeneration、ClaudeTextGeneration、CodexTextGeneration、OpenCode2TextGeneration.fixture、TextGeneration | [源码目录](https://github.com/pingdotgg/t3code/tree/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/apps/server/src/textGeneration) |
| `triage` | 见功能分组 | 3 个实现文件，3 个上游测试文件。例：TriageService、triagePrompt、triageSession | [源码目录](https://github.com/pingdotgg/t3code/tree/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/apps/server/src/triage) |
| `usage` | 见功能分组 | 9 个实现文件，8 个上游测试文件。例：CodexUsageHistory、UsageLimitSources、UsageService、cliproxyApi、usageAggregation | [源码目录](https://github.com/pingdotgg/t3code/tree/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/apps/server/src/usage) |
| `utils` | 见功能分组 | 1 个实现文件，1 个上游测试文件。例：subscribeBeforeSnapshot | [源码目录](https://github.com/pingdotgg/t3code/tree/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/apps/server/src/utils) |
| `vcs` | 见功能分组 | 15 个实现文件，8 个上游测试文件。例：CheckoutCloner、GitVcsDriver、GitVcsDriverCore、VcsAutomaticFetchInterval、VcsDriver | [源码目录](https://github.com/pingdotgg/t3code/tree/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/apps/server/src/vcs) |
| `workflows` | 见功能分组 | 16 个实现文件，5 个上游测试文件。例：WorkflowAgentLinks、WorkflowAgentThreads、WorkflowAgents、WorkflowEngine、WorkflowForge | [源码目录](https://github.com/pingdotgg/t3code/tree/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/apps/server/src/workflows) |
| `workspace` | 见功能分组 | 15 个实现文件，7 个上游测试文件。例：IgnorePatterns、KnownWorkspaces、LayoutCommandApprovalWrites、LayoutCommandApprovals、TaskFolderStore | [源码目录](https://github.com/pingdotgg/t3code/tree/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/apps/server/src/workspace) |

## 服务器设置

| 功能或入口 | 基线状态 | 说明 | 官方定义 |
|---|---|---|---|
| `favorites` | 待验收 | 默认值、变更权限、持久化和对应功能效果 | [settings.ts L1412](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/settings.ts#L1412) |
| `providerModelPreferences` | 待验收 | 默认值、变更权限、持久化和对应功能效果 | [settings.ts L1413](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/settings.ts#L1413) |
| `worktreeCleanup` | 待验收 | 默认值、变更权限、持久化和对应功能效果 | [settings.ts L1416](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/settings.ts#L1416) |
| `storageCleanup` | 待验收 | 默认值、变更权限、持久化和对应功能效果 | [settings.ts L1417](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/settings.ts#L1417) |
| `worktreesDirectory` | 待验收 | 默认值、变更权限、持久化和对应功能效果 | [settings.ts L1421](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/settings.ts#L1421) |
| `fastWorktreeCheckout` | 待验收 | 默认值、变更权限、持久化和对应功能效果 | [settings.ts L1423](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/settings.ts#L1423) |
| `previousWorktreesDirectories` | 待验收 | 默认值、变更权限、持久化和对应功能效果 | [settings.ts L1425](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/settings.ts#L1425) |
| `responseStreamingMode` | 待验收 | 默认值、变更权限、持久化和对应功能效果 | [settings.ts L1428](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/settings.ts#L1428) |
| `agentFeedback` | 待验收 | 默认值、变更权限、持久化和对应功能效果 | [settings.ts L1431](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/settings.ts#L1431) |
| `enableProviderUpdateChecks` | 待验收 | 默认值、变更权限、持久化和对应功能效果 | [settings.ts L1434](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/settings.ts#L1434) |
| `continueThreadsAfterServerUpdate` | 待验收 | 默认值、变更权限、持久化和对应功能效果 | [settings.ts L1435](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/settings.ts#L1435) |
| `keepAwakeWhileAgentsWork` | 待验收 | 默认值、变更权限、持久化和对应功能效果 | [settings.ts L1439](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/settings.ts#L1439) |
| `requireConnectDeviceApproval` | 待验收 | 默认值、变更权限、持久化和对应功能效果 | [settings.ts L1441](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/settings.ts#L1441) |
| `enableAgentBrowserAccess` | 待验收 | 默认值、变更权限、持久化和对应功能效果 | [settings.ts L1445](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/settings.ts#L1445) |
| `enablePreviewTunnel` | 待验收 | 默认值、变更权限、持久化和对应功能效果 | [settings.ts L1447](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/settings.ts#L1447) |
| `cloudSpeechCredentials` | 待验收 | 默认值、变更权限、持久化和对应功能效果 | [settings.ts L1448](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/settings.ts#L1448) |
| `speechModelId` | 待验收 | 默认值、变更权限、持久化和对应功能效果 | [settings.ts L1451](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/settings.ts#L1451) |
| `speechAcceleration` | 待验收 | 默认值、变更权限、持久化和对应功能效果 | [settings.ts L1454](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/settings.ts#L1454) |
| `speechModelUnloadTimeout` | 待验收 | 默认值、变更权限、持久化和对应功能效果 | [settings.ts L1455](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/settings.ts#L1455) |
| `speechProjectCustomWords` | 待验收 | 默认值、变更权限、持久化和对应功能效果 | [settings.ts L1459](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/settings.ts#L1459) |
| `speechPostProcessingModelSelection` | 待验收 | 默认值、变更权限、持久化和对应功能效果 | [settings.ts L1461](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/settings.ts#L1461) |
| `projectAgentBrowserAccessOverrides` | 待验收 | 默认值、变更权限、持久化和对应功能效果 | [settings.ts L1464](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/settings.ts#L1464) |
| `defaultAutoPull` | 待验收 | 默认值、变更权限、持久化和对应功能效果 | [settings.ts L1467](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/settings.ts#L1467) |
| `defaultProjectScripts` | 待验收 | 默认值、变更权限、持久化和对应功能效果 | [settings.ts L1468](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/settings.ts#L1468) |
| `projectScriptOverrides` | 待验收 | 默认值、变更权限、持久化和对应功能效果 | [settings.ts L1471](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/settings.ts#L1471) |
| `projectAutoPullOverrides` | 待验收 | 默认值、变更权限、持久化和对应功能效果 | [settings.ts L1474](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/settings.ts#L1474) |
| `defaultModelSelection` | 待验收 | 默认值、变更权限、持久化和对应功能效果 | [settings.ts L1477](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/settings.ts#L1477) |
| `fallbackModelSelection` | 待验收 | 默认值、变更权限、持久化和对应功能效果 | [settings.ts L1480](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/settings.ts#L1480) |
| `defaultRuntimeMode` | 待验收 | 默认值、变更权限、持久化和对应功能效果 | [settings.ts L1483](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/settings.ts#L1483) |
| `projectSettingsOverrides` | 待验收 | 默认值、变更权限、持久化和对应功能效果 | [settings.ts L1487](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/settings.ts#L1487) |
| `projectSettingsFolded` | 待验收 | 默认值、变更权限、持久化和对应功能效果 | [settings.ts L1492](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/settings.ts#L1492) |
| `enableAgentDeviceAccess` | 待验收 | 默认值、变更权限、持久化和对应功能效果 | [settings.ts L1494](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/settings.ts#L1494) |
| `enableDeviceSupport` | 待验收 | 默认值、变更权限、持久化和对应功能效果 | [settings.ts L1496](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/settings.ts#L1496) |
| `deviceOnboardingCompleted` | 待验收 | 默认值、变更权限、持久化和对应功能效果 | [settings.ts L1497](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/settings.ts#L1497) |
| `deviceHosts` | 待验收 | 默认值、变更权限、持久化和对应功能效果 | [settings.ts L1498](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/settings.ts#L1498) |
| `easDeviceHosts` | 待验收 | 默认值、变更权限、持久化和对应功能效果 | [settings.ts L1499](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/settings.ts#L1499) |
| `simlockDeviceHosts` | 待验收 | 默认值、变更权限、持久化和对应功能效果 | [settings.ts L1500](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/settings.ts#L1500) |
| `simlockDeviceHostsEnabled` | 待验收 | 默认值、变更权限、持久化和对应功能效果 | [settings.ts L1502](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/settings.ts#L1502) |
| `sidebarAutoSettleAfterDays` | 待验收 | 默认值、变更权限、持久化和对应功能效果 | [settings.ts L1503](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/settings.ts#L1503) |
| `compactIdleThreads` | 待验收 | 默认值、变更权限、持久化和对应功能效果 | [settings.ts L1506](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/settings.ts#L1506) |
| `idleCompaction` | 待验收 | 默认值、变更权限、持久化和对应功能效果 | [settings.ts L1509](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/settings.ts#L1509) |
| `snoozeLimitedThreads` | 待验收 | 默认值、变更权限、持久化和对应功能效果 | [settings.ts L1510](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/settings.ts#L1510) |
| `autoResumeLimitedThreads` | 待验收 | 默认值、变更权限、持久化和对应功能效果 | [settings.ts L1511](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/settings.ts#L1511) |
| `snoozePresets` | 待验收 | 默认值、变更权限、持久化和对应功能效果 | [settings.ts L1512](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/settings.ts#L1512) |
| `hiddenThreadTags` | 待验收 | 默认值、变更权限、持久化和对应功能效果 | [settings.ts L1516](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/settings.ts#L1516) |
| `hideTaggedThreads` | 待验收 | 默认值、变更权限、持久化和对应功能效果 | [settings.ts L1526](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/settings.ts#L1526) |
| `guestSharingEnabled` | 待验收 | 默认值、变更权限、持久化和对应功能效果 | [settings.ts L1528](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/settings.ts#L1528) |
| `linkedEnvironmentsEnabled` | 待验收 | 默认值、变更权限、持久化和对应功能效果 | [settings.ts L1533](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/settings.ts#L1533) |
| `workflowsEnabled` | 待验收 | 默认值、变更权限、持久化和对应功能效果 | [settings.ts L1535](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/settings.ts#L1535) |
| `workflowSkippedRunsKept` | 待验收 | 默认值、变更权限、持久化和对应功能效果 | [settings.ts L1537](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/settings.ts#L1537) |
| `promptSuggestionsEnabled` | 待验收 | 默认值、变更权限、持久化和对应功能效果 | [settings.ts L1541](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/settings.ts#L1541) |
| `sidebarAutoSettleKeepPullRequests` | 待验收 | 默认值、变更权限、持久化和对应功能效果 | [settings.ts L1542](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/settings.ts#L1542) |
| `sidebarAutoSettleOnMerge` | 待验收 | 默认值、变更权限、持久化和对应功能效果 | [settings.ts L1545](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/settings.ts#L1545) |
| `backgroundActivity` | 待验收 | 默认值、变更权限、持久化和对应功能效果 | [settings.ts L1546](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/settings.ts#L1546) |
| `automaticGitFetchInterval` | 待验收 | 默认值、变更权限、持久化和对应功能效果 | [settings.ts L1548](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/settings.ts#L1548) |
| `providerHealthRefreshInterval` | 待验收 | 默认值、变更权限、持久化和对应功能效果 | [settings.ts L1553](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/settings.ts#L1553) |
| `backgroundActivityProfile` | 待验收 | 默认值、变更权限、持久化和对应功能效果 | [settings.ts L1558](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/settings.ts#L1558) |
| `defaultTheme` | 部分实现 | 默认值、变更权限、持久化和对应功能效果 | [settings.ts L1561](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/settings.ts#L1561) |
| `defaultThemeSetAt` | 部分实现 | 默认值、变更权限、持久化和对应功能效果 | [settings.ts L1563](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/settings.ts#L1563) |
| `defaultAppearance` | 待验收 | 默认值、变更权限、持久化和对应功能效果 | [settings.ts L1566](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/settings.ts#L1566) |
| `defaultAppearanceSetAt` | 待验收 | 默认值、变更权限、持久化和对应功能效果 | [settings.ts L1569](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/settings.ts#L1569) |
| `environmentIcon` | 待验收 | 默认值、变更权限、持久化和对应功能效果 | [settings.ts L1572](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/settings.ts#L1572) |
| `defaultThreadEnvMode` | 待验收 | 默认值、变更权限、持久化和对应功能效果 | [settings.ts L1576](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/settings.ts#L1576) |
| `newWorktreesStartFromOrigin` | 待验收 | 默认值、变更权限、持久化和对应功能效果 | [settings.ts L1577](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/settings.ts#L1577) |
| `worktreeSubmodules` | 待验收 | 默认值、变更权限、持久化和对应功能效果 | [settings.ts L1581](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/settings.ts#L1581) |
| `addProjectBaseDirectory` | 待验收 | 默认值、变更权限、持久化和对应功能效果 | [settings.ts L1584](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/settings.ts#L1584) |
| `ghqCloneLayout` | 待验收 | 默认值、变更权限、持久化和对应功能效果 | [settings.ts L1586](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/settings.ts#L1586) |
| `textGenerationModelSelection` | 待验收 | 默认值、变更权限、持久化和对应功能效果 | [settings.ts L1587](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/settings.ts#L1587) |
| `threadTitleInstructions` | 待验收 | 默认值、变更权限、持久化和对应功能效果 | [settings.ts L1601](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/settings.ts#L1601) |
| `branchNamingMode` | 待验收 | 默认值、变更权限、持久化和对应功能效果 | [settings.ts L1602](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/settings.ts#L1602) |
| `branchNamePrefix` | 待验收 | 默认值、变更权限、持久化和对应功能效果 | [settings.ts L1605](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/settings.ts#L1605) |
| `branchNameInstructions` | 待验收 | 默认值、变更权限、持久化和对应功能效果 | [settings.ts L1606](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/settings.ts#L1606) |
| `removeAgentCreditsOnMerge` | 待验收 | 默认值、变更权限、持久化和对应功能效果 | [settings.ts L1607](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/settings.ts#L1607) |
| `sourceControlWritingStyle` | 待验收 | 默认值、变更权限、持久化和对应功能效果 | [settings.ts L1608](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/settings.ts#L1608) |
| `sourceControlWriterModelSelection` | 待验收 | 默认值、变更权限、持久化和对应功能效果 | [settings.ts L1611](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/settings.ts#L1611) |
| `reviewGuidesEnabled` | 待验收 | 默认值、变更权限、持久化和对应功能效果 | [settings.ts L1614](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/settings.ts#L1614) |
| `reviewGuideModelSelection` | 待验收 | 默认值、变更权限、持久化和对应功能效果 | [settings.ts L1615](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/settings.ts#L1615) |
| `reviewGuideInstructions` | 待验收 | 默认值、变更权限、持久化和对应功能效果 | [settings.ts L1618](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/settings.ts#L1618) |
| `pullRequestMergeMethod` | 待验收 | 默认值、变更权限、持久化和对应功能效果 | [settings.ts L1620](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/settings.ts#L1620) |
| `providerInstances` | 待验收 | 默认值、变更权限、持久化和对应功能效果 | [settings.ts L1625](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/settings.ts#L1625) |
| `observability` | 待验收 | 默认值、变更权限、持久化和对应功能效果 | [settings.ts L1628](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/settings.ts#L1628) |
| `sourceControlHosts` | 部分实现 | GitHub 主机凭据、密钥遮蔽、旧文件迁移和写入回滚已对照 | [settings.ts L1629](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/settings.ts#L1629) |
| `offeredSourceControlProviders` | 待验收 | 默认值、变更权限、持久化和对应功能效果 | [settings.ts L1633](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/settings.ts#L1633) |
| `usageLimitSources` | 待验收 | 默认值、变更权限、持久化和对应功能效果 | [settings.ts L1637](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/settings.ts#L1637) |
| `textGenerators` | 待验收 | 默认值、变更权限、持久化和对应功能效果 | [settings.ts L1640](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/settings.ts#L1640) |
| `secretProviders` | 待验收 | 默认值、变更权限、持久化和对应功能效果 | [settings.ts L1643](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/settings.ts#L1643) |
| `usageHistoryRetentionDays` | 待验收 | 默认值、变更权限、持久化和对应功能效果 | [settings.ts L1647](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/settings.ts#L1647) |
| `usagePriceOverrides` | 待验收 | 默认值、变更权限、持久化和对应功能效果 | [settings.ts L1651](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/settings.ts#L1651) |
| `usageModelAliases` | 待验收 | 默认值、变更权限、持久化和对应功能效果 | [settings.ts L1655](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/settings.ts#L1655) |
| `usageModelFilter` | 待验收 | 默认值、变更权限、持久化和对应功能效果 | [settings.ts L1660](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/settings.ts#L1660) |

## 共享包与外部集成

| 功能或入口 | 基线状态 | 说明 | 官方定义 |
|---|---|---|---|
| `client-runtime` | 见功能分组 | 核对后端消费者；客户端共享契约也用于联调 | [包源码](https://github.com/pingdotgg/t3code/tree/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/client-runtime) |
| `contracts` | 见功能分组 | 核对后端消费者；客户端共享契约也用于联调 | [包源码](https://github.com/pingdotgg/t3code/tree/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts) |
| `effect-acp` | 见功能分组 | 核对后端消费者；客户端共享契约也用于联调 | [包源码](https://github.com/pingdotgg/t3code/tree/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/effect-acp) |
| `effect-codex-app-server` | 见功能分组 | 核对后端消费者；客户端共享契约也用于联调 | [包源码](https://github.com/pingdotgg/t3code/tree/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/effect-codex-app-server) |
| `issue-tracker-linear` | 见功能分组 | 核对后端消费者；客户端共享契约也用于联调 | [包源码](https://github.com/pingdotgg/t3code/tree/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/issue-tracker-linear) |
| `provider-acp` | 见功能分组 | 核对后端消费者；客户端共享契约也用于联调 | [包源码](https://github.com/pingdotgg/t3code/tree/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/provider-acp) |
| `provider-acp-registry` | 见功能分组 | 核对后端消费者；客户端共享契约也用于联调 | [包源码](https://github.com/pingdotgg/t3code/tree/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/provider-acp-registry) |
| `provider-core` | 见功能分组 | 核对后端消费者；客户端共享契约也用于联调 | [包源码](https://github.com/pingdotgg/t3code/tree/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/provider-core) |
| `provider-cursor` | 见功能分组 | 核对后端消费者；客户端共享契约也用于联调 | [包源码](https://github.com/pingdotgg/t3code/tree/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/provider-cursor) |
| `provider-fx` | 见功能分组 | 核对后端消费者；客户端共享契约也用于联调 | [包源码](https://github.com/pingdotgg/t3code/tree/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/provider-fx) |
| `provider-grok` | 见功能分组 | 核对后端消费者；客户端共享契约也用于联调 | [包源码](https://github.com/pingdotgg/t3code/tree/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/provider-grok) |
| `provider-kiro` | 见功能分组 | 核对后端消费者；客户端共享契约也用于联调 | [包源码](https://github.com/pingdotgg/t3code/tree/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/provider-kiro) |
| `provider-muse` | 见功能分组 | 核对后端消费者；客户端共享契约也用于联调 | [包源码](https://github.com/pingdotgg/t3code/tree/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/provider-muse) |
| `provider-opencode` | 见功能分组 | 核对后端消费者；客户端共享契约也用于联调 | [包源码](https://github.com/pingdotgg/t3code/tree/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/provider-opencode) |
| `provider-pi` | 见功能分组 | 核对后端消费者；客户端共享契约也用于联调 | [包源码](https://github.com/pingdotgg/t3code/tree/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/provider-pi) |
| `secret-provider-core` | 见功能分组 | 核对后端消费者；客户端共享契约也用于联调 | [包源码](https://github.com/pingdotgg/t3code/tree/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/secret-provider-core) |
| `secret-provider-definitions` | 见功能分组 | 核对后端消费者；客户端共享契约也用于联调 | [包源码](https://github.com/pingdotgg/t3code/tree/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/secret-provider-definitions) |
| `secret-provider-onepassword` | 见功能分组 | 核对后端消费者；客户端共享契约也用于联调 | [包源码](https://github.com/pingdotgg/t3code/tree/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/secret-provider-onepassword) |
| `shared` | 见功能分组 | 核对后端消费者；客户端共享契约也用于联调 | [包源码](https://github.com/pingdotgg/t3code/tree/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/shared) |
| `source-control-azure-devops` | 当前范围外 | 该托管驱动仅作上游记录 | [包源码](https://github.com/pingdotgg/t3code/tree/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/source-control-azure-devops) |
| `source-control-bitbucket` | 当前范围外 | 该托管驱动仅作上游记录 | [包源码](https://github.com/pingdotgg/t3code/tree/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/source-control-bitbucket) |
| `source-control-core` | 见功能分组 | 核对后端消费者；客户端共享契约也用于联调 | [包源码](https://github.com/pingdotgg/t3code/tree/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/source-control-core) |
| `source-control-cursor-origin` | 当前范围外 | 该托管驱动仅作上游记录 | [包源码](https://github.com/pingdotgg/t3code/tree/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/source-control-cursor-origin) |
| `source-control-definitions` | 见功能分组 | 核对后端消费者；客户端共享契约也用于联调 | [包源码](https://github.com/pingdotgg/t3code/tree/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/source-control-definitions) |
| `source-control-forgejo` | 当前范围外 | 该托管驱动仅作上游记录 | [包源码](https://github.com/pingdotgg/t3code/tree/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/source-control-forgejo) |
| `source-control-gitcafe` | 当前范围外 | 该托管驱动仅作上游记录 | [包源码](https://github.com/pingdotgg/t3code/tree/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/source-control-gitcafe) |
| `source-control-github` | 见功能分组 | 核对后端消费者；客户端共享契约也用于联调 | [包源码](https://github.com/pingdotgg/t3code/tree/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/source-control-github) |
| `source-control-gitlab` | 当前范围外 | 该托管驱动仅作上游记录 | [包源码](https://github.com/pingdotgg/t3code/tree/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/source-control-gitlab) |
| `source-control-tanstack-source` | 当前范围外 | 该托管驱动仅作上游记录 | [包源码](https://github.com/pingdotgg/t3code/tree/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/source-control-tanstack-source) |
| `ssh` | 见功能分组 | 核对后端消费者；客户端共享契约也用于联调 | [包源码](https://github.com/pingdotgg/t3code/tree/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/ssh) |
| `tailscale` | 见功能分组 | 核对后端消费者；客户端共享契约也用于联调 | [包源码](https://github.com/pingdotgg/t3code/tree/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/tailscale) |

## 外部 Relay 契约

| 功能或入口 | 基线状态 | 说明 | 官方定义 |
|---|---|---|---|
| `GET /health` | 外部服务 | health · 按本地后端实际消费范围联调 | [relay.ts L1009](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/relay.ts#L1009) |
| `GET /.well-known/oauth-authorization-server` | 外部服务 | authorizationServer · 按本地后端实际消费范围联调 | [relay.ts L1018](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/relay.ts#L1018) |
| `GET /.well-known/oauth-protected-resource` | 外部服务 | protectedResource · 按本地后端实际消费范围联调 | [relay.ts L1021](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/relay.ts#L1021) |
| `POST /v1/mobile/devices` | 外部服务 | registerDevice · 按本地后端实际消费范围联调 | [relay.ts L1027](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/relay.ts#L1027) |
| `POST /v1/mobile/live-activities` | 外部服务 | registerLiveActivity · 按本地后端实际消费范围联调 | [relay.ts L1038](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/relay.ts#L1038) |
| `GET /v1/mobile/agent-activity` | 外部服务 | getAgentActivitySnapshot · 按本地后端实际消费范围联调 | [relay.ts L1054](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/relay.ts#L1054) |
| `DELETE /v1/mobile/devices/:deviceId` | 外部服务 | unregisterDevice · 按本地后端实际消费范围联调 | [relay.ts L1064](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/relay.ts#L1064) |
| `GET /v1/environments` | 外部服务 | listEnvironments · 按本地后端实际消费范围联调 | [relay.ts L1087](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/relay.ts#L1087) |
| `GET /v1/client/devices` | 外部服务 | listDevices · 按本地后端实际消费范围联调 | [relay.ts L1092](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/relay.ts#L1092) |
| `GET /v2/client/devices` | 外部服务 | listDevicesV2 · 按本地后端实际消费范围联调 | [relay.ts L1097](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/relay.ts#L1097) |
| `POST /v1/client/environment-links` | 外部服务 | linkEnvironment · 按本地后端实际消费范围联调 | [relay.ts L1102](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/relay.ts#L1102) |
| `POST /v1/client/environment-link-challenges` | 外部服务 | createEnvironmentLinkChallenge · 按本地后端实际消费范围联调 | [relay.ts L1108](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/relay.ts#L1108) |
| `DELETE /v1/client/environment-links/:environmentId` | 外部服务 | unlinkEnvironment · 按本地后端实际消费范围联调 | [relay.ts L1118](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/relay.ts#L1118) |
| `DELETE /v1/client/environment-links/:environmentId/tunnel` | 外部服务 | releaseEnvironmentTunnel · 按本地后端实际消费范围联调 | [relay.ts L1124](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/relay.ts#L1124) |
| `GET /v1/client/t3chat-link` | 外部服务 | getT3ChatLink · 按本地后端实际消费范围联调 | [relay.ts L1139](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/relay.ts#L1139) |
| `POST /v1/client/t3chat-link-requests` | 外部服务 | createT3ChatLinkRequest · 按本地后端实际消费范围联调 | [relay.ts L1144](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/relay.ts#L1144) |
| `DELETE /v1/client/t3chat-link` | 外部服务 | unlinkT3Chat · 按本地后端实际消费范围联调 | [relay.ts L1149](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/relay.ts#L1149) |
| `POST /v1/client/dpop-token` | 外部服务 | exchangeDpopAccessToken · 按本地后端实际消费范围联调 | [relay.ts L1158](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/relay.ts#L1158) |
| `POST /v1/environments/:environmentId/connect` | 外部服务 | connectEnvironment · 按本地后端实际消费范围联调 | [relay.ts L1178](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/relay.ts#L1178) |
| `POST /v1/environments/:environmentId/status` | 外部服务 | getEnvironmentStatus · 按本地后端实际消费范围联调 | [relay.ts L1192](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/relay.ts#L1192) |
| `POST /v1/environments/:environmentId/tunnel/recovery` | 外部服务 | registerManagedEndpointRecovery · 按本地后端实际消费范围联调 | [relay.ts L1223](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/relay.ts#L1223) |
| `POST /v1/environments/:environmentId/tunnel` | 外部服务 | recoverManagedEndpoint · 按本地后端实际消费范围联调 | [relay.ts L1235](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/relay.ts#L1235) |
| `POST /v1/environments/:environmentId/threads/:threadId/agent-activity` | 外部服务 | publishAgentActivity · 按本地后端实际消费范围联调 | [relay.ts L1243](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/relay.ts#L1243) |
| `POST /v1/environments/:environmentId/link-preferences` | 外部服务 | updateLinkPreferences · 按本地后端实际消费范围联调 | [relay.ts L1256](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/relay.ts#L1256) |
| `POST /v1/environments/:environmentId/live-activity-preference` | 外部服务 | updateLiveActivityPreference · 按本地后端实际消费范围联调 | [relay.ts L1266](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/relay.ts#L1266) |
| `POST /v1/environments/:environmentId/hooks/wake` | 外部服务 | wakeHeldHooks · 按本地后端实际消费范围联调 | [relay.ts L1279](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/relay.ts#L1279) |
| `POST /v1/hooks/:endpointKey/:hookId/:token` | 外部服务 | forwardPost · 按本地后端实际消费范围联调 | [relay.ts L1302](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/relay.ts#L1302) |
| `PUT /v1/hooks/:endpointKey/:hookId/:token` | 外部服务 | forwardPut · 按本地后端实际消费范围联调 | [relay.ts L1303](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/relay.ts#L1303) |
| `PATCH /v1/hooks/:endpointKey/:hookId/:token` | 外部服务 | forwardPatch · 按本地后端实际消费范围联调 | [relay.ts L1304](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/relay.ts#L1304) |
| `GET /v1/hooks/:endpointKey/:hookId/:token` | 外部服务 | forwardGet · 按本地后端实际消费范围联调 | [relay.ts L1305](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/relay.ts#L1305) |
| `POST /v1/mobile/observe/:projectId/v1/:signal` | 外部服务 | ingest · 按本地后端实际消费范围联调 | [relay.ts L1319](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/relay.ts#L1319) |
| `POST /v1/webhooks/clerk` | 外部服务 | clerk · 按本地后端实际消费范围联调 | [relay.ts L1327](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/packages/contracts/src/relay.ts#L1327) |

## 官方用户功能指南

| 功能或入口 | 基线状态 | 说明 | 官方定义 |
|---|---|---|---|
| `activity-log` | 场景依据 | Activity log | [activity-log.md L1](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/docs/user/activity-log.md#L1) |
| `appearance` | 场景依据 | Appearance and themes | [appearance.md L1](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/docs/user/appearance.md#L1) |
| `background-service` | 场景依据 | Running T3 Code in the background | [background-service.md L1](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/docs/user/background-service.md#L1) |
| `browser-import` | 场景依据 | Import browser sessions | [browser-import.md L1](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/docs/user/browser-import.md#L1) |
| `browser` | 场景依据 | Built-in browser | [browser.md L1](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/docs/user/browser.md#L1) |
| `cli` | 场景依据 | CLI reference (`t3`) | [cli.md L1](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/docs/user/cli.md#L1) |
| `composer` | 场景依据 | Messages and context | [composer.md L1](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/docs/user/composer.md#L1) |
| `cursor` | 场景依据 | Cursor | [cursor.md L1](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/docs/user/cursor.md#L1) |
| `default-browser` | 场景依据 | Use T3 Code as your default browser | [default-browser.md L1](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/docs/user/default-browser.md#L1) |
| `devices` | 场景依据 | Devices | [devices.md L1](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/docs/user/devices.md#L1) |
| `diagnostics` | 场景依据 | Maintenance, power, and diagnostics | [diagnostics.md L1](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/docs/user/diagnostics.md#L1) |
| `diffs` | 场景依据 | Diffs and workspace files | [diffs.md L1](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/docs/user/diffs.md#L1) |
| `faq` | 场景依据 | FAQ | [faq.md L1](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/docs/user/faq.md#L1) |
| `guest-links` | 场景依据 | Guest links | [guest-links.md L1](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/docs/user/guest-links.md#L1) |
| `html-renders` | 场景依据 | Visual replies and MCP apps | [html-renders.md L1](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/docs/user/html-renders.md#L1) |
| `install` | 场景依据 | Install T3 Code | [install.md L1](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/docs/user/install.md#L1) |
| `keybindings` | 场景依据 | Keybindings | [keybindings.md L1](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/docs/user/keybindings.md#L1) |
| `keyboard-focus` | 场景依据 | Keyboard focus | [keyboard-focus.md L1](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/docs/user/keyboard-focus.md#L1) |
| `managed-policy` | 场景依据 | Managed policy | [managed-policy.md L1](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/docs/user/managed-policy.md#L1) |
| `mobile-notifications` | 场景依据 | Mobile notifications | [mobile-notifications.md L1](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/docs/user/mobile-notifications.md#L1) |
| `multi-repo-projects` | 场景依据 | Projects with several repositories | [multi-repo-projects.md L1](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/docs/user/multi-repo-projects.md#L1) |
| `open-source-licenses` | 场景依据 | Open source licenses | [open-source-licenses.md L1](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/docs/user/open-source-licenses.md#L1) |
| `outside-agents` | 场景依据 | Outside agents | [outside-agents.md L1](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/docs/user/outside-agents.md#L1) |
| `permission-modes` | 场景依据 | Permission modes | [permission-modes.md L1](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/docs/user/permission-modes.md#L1) |
| `portable-handoffs` | 场景依据 | Context in portable handoffs | [portable-handoffs.md L1](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/docs/user/portable-handoffs.md#L1) |
| `project-settings` | 场景依据 | Settings and project overrides | [project-settings.md L1](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/docs/user/project-settings.md#L1) |
| `prompt-links` | 场景依据 | Prompt links | [prompt-links.md L1](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/docs/user/prompt-links.md#L1) |
| `providers-acp` | 场景依据 | ACP providers | [providers-acp.md L1](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/docs/user/providers-acp.md#L1) |
| `providers-antigravity` | 场景依据 | Antigravity | [providers-antigravity.md L1](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/docs/user/providers-antigravity.md#L1) |
| `providers-claude` | 场景依据 | Claude | [providers-claude.md L1](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/docs/user/providers-claude.md#L1) |
| `providers-codex` | 场景依据 | Codex | [providers-codex.md L1](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/docs/user/providers-codex.md#L1) |
| `providers-fx` | 场景依据 | fx | [providers-fx.md L1](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/docs/user/providers-fx.md#L1) |
| `providers-grok` | 场景依据 | Grok Build | [providers-grok.md L1](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/docs/user/providers-grok.md#L1) |
| `providers-kiro` | 场景依据 | Kiro | [providers-kiro.md L1](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/docs/user/providers-kiro.md#L1) |
| `providers-muse` | 场景依据 | Muse Code | [providers-muse.md L1](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/docs/user/providers-muse.md#L1) |
| `providers-opencode` | 场景依据 | OpenCode | [providers-opencode.md L1](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/docs/user/providers-opencode.md#L1) |
| `providers-pi` | 场景依据 | Pi | [providers-pi.md L1](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/docs/user/providers-pi.md#L1) |
| `question-attachments` | 场景依据 | Files in question answers | [question-attachments.md L1](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/docs/user/question-attachments.md#L1) |
| `remote-access` | 场景依据 | Remote access | [remote-access.md L1](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/docs/user/remote-access.md#L1) |
| `secrets-1password-connect` | 场景依据 | 1Password Connect on a remote server | [secrets-1password-connect.md L1](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/docs/user/secrets-1password-connect.md#L1) |
| `secrets-1password-service-account` | 场景依据 | 1Password service account on a remote server | [secrets-1password-service-account.md L1](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/docs/user/secrets-1password-service-account.md#L1) |
| `secrets` | 场景依据 | Secrets | [secrets.md L1](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/docs/user/secrets.md#L1) |
| `snap-shot` | 场景依据 | SnapShots | [snap-shot.md L1](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/docs/user/snap-shot.md#L1) |
| `source-control` | 场景依据 | Source control | [source-control.md L1](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/docs/user/source-control.md#L1) |
| `subagents` | 场景依据 | Subagents and delegation | [subagents.md L1](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/docs/user/subagents.md#L1) |
| `t3-connect-troubleshooting` | 场景依据 | T3 Connect troubleshooting | [t3-connect-troubleshooting.md L1](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/docs/user/t3-connect-troubleshooting.md#L1) |
| `t3-json` | 场景依据 | Project configuration (`t3.json`) and actions | [t3-json.md L1](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/docs/user/t3-json.md#L1) |
| `telemetry` | 场景依据 | Product usage data and diagnostics | [telemetry.md L1](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/docs/user/telemetry.md#L1) |
| `terminal` | 场景依据 | Terminal | [terminal.md L1](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/docs/user/terminal.md#L1) |
| `text-generation` | 场景依据 | Text generation models | [text-generation.md L1](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/docs/user/text-generation.md#L1) |
| `thread-migration` | 场景依据 | Threads from older T3 Code versions | [thread-migration.md L1](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/docs/user/thread-migration.md#L1) |
| `thread-sidebar` | 场景依据 | Working with threads | [thread-sidebar.md L1](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/docs/user/thread-sidebar.md#L1) |
| `triage` | 场景依据 | Triage an issue | [triage.md L1](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/docs/user/triage.md#L1) |
| `updating` | 场景依据 | Updating T3 Code | [updating.md L1](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/docs/user/updating.md#L1) |
| `usage` | 场景依据 | Usage and limits | [usage.md L1](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/docs/user/usage.md#L1) |
| `voice-input` | 场景依据 | Voice input | [voice-input.md L1](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/docs/user/voice-input.md#L1) |
| `welcome-page` | 场景依据 | Welcome page | [welcome-page.md L1](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/docs/user/welcome-page.md#L1) |
| `workflows` | 场景依据 | Workflows | [workflows.md L1](https://github.com/pingdotgg/t3code/blob/bc0f04da94f64b5e487c598761a43b4cf06b2ac9/docs/user/workflows.md#L1) |
