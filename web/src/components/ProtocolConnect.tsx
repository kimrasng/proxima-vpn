import { useState } from "react";
import { useTranslation } from "react-i18next";
import {
  Alert, Box, Button, Container, CopyToClipboard, FormField, Header,
  Input, Modal, Select, SpaceBetween, Spinner,
} from "@cloudscape-design/components";
import { QRCodeSVG } from "qrcode.react";
import { ApiError } from "../api/client";
import * as userApi from "../api/user";
import type { Device } from "../api/types";
import { useUserResource } from "../hooks/useUserResource";

function WireGuardConnect({ routes, refresh }: {
  routes: { id: string; name: string }[];
  refresh: () => void;
}) {
  const { t } = useTranslation();
  const devices = useUserResource(userApi.listWireGuardDevices);
  const [routeId, setRouteId] = useState<string>();
  const [deviceId, setDeviceId] = useState<string>();
  const [name, setName] = useState("");
  const [pending, setPending] = useState(false);
  const [error, setError] = useState("");
  const [removing, setRemoving] = useState<Device>();
  const [configQr, setConfigQr] = useState("");
  const route = routes.find((item) => item.id === routeId) ?? routes[0];
  const device = devices.data?.find((item) => item.id === deviceId) ?? devices.data?.[0];

  async function create() {
    setPending(true);
    setError("");
    try {
      const created = await userApi.createWireGuardDevice(name.trim());
      devices.setData((previous) => [...(previous ?? []), created]);
      setDeviceId(created.id);
      setName("");
    } catch (err) {
      const limit = err instanceof ApiError && (err.body as { error?: string } | undefined)?.error === "device limit reached";
      setError(limit ? t("user.protocolConnect.deviceLimit") : t("user.protocolConnect.createError"));
    } finally {
      setPending(false);
    }
  }

  async function remove() {
    if (!removing) return;
    setPending(true);
    setError("");
    try {
      await userApi.removeWireGuardDevice(removing.id);
      devices.setData((previous) => previous?.filter((item) => item.id !== removing.id) ?? []);
      setRemoving(undefined);
    } catch {
      setError(t("user.protocolConnect.removeError"));
      setRemoving(undefined);
    } finally {
      setPending(false);
    }
  }

  async function exportConfig(showQr: boolean) {
    if (!route || !device) return;
    setPending(true);
    setError("");
    try {
      const config = await userApi.getWireGuardProfile(device.id, route.id);
      if (showQr) {
        setConfigQr(config);
      } else {
        const url = URL.createObjectURL(new Blob([config], { type: "text/plain" }));
        const link = document.createElement("a");
        link.href = url;
        link.download = "Proxima.conf";
        link.click();
        window.setTimeout(() => URL.revokeObjectURL(url), 1000);
      }
    } catch {
      setError(t("user.protocolConnect.profileError"));
      refresh();
    } finally {
      setPending(false);
    }
  }

  if (devices.loading) return <Spinner />;
  if (devices.error) {
    return <Alert type="error" action={<Button onClick={devices.refresh}>{t("user.dashboard.retry")}</Button>}>
      {t("user.protocolConnect.loadDevicesError")}
    </Alert>;
  }

  return (
    <SpaceBetween size="m">
      {routes.length === 0 && <Alert>{t("user.protocolConnect.unavailable")}</Alert>}
      {error && <Alert type="error">{error}</Alert>}
      {route && <FormField label={t("user.protocolConnect.route")}>
        <Select
          selectedOption={{ value: route.id, label: route.name }}
          options={routes.map((item) => ({ value: item.id, label: item.name }))}
          onChange={({ detail }) => setRouteId(detail.selectedOption.value)}
          disabled={pending}
        />
      </FormField>}
      {device && <>
        <FormField label={t("user.protocolConnect.device")}>
          <Select
            selectedOption={{ value: device.id, label: device.name }}
            options={devices.data?.map((item) => ({ value: item.id, label: item.name })) ?? []}
            onChange={({ detail }) => setDeviceId(detail.selectedOption.value)}
            disabled={pending}
          />
        </FormField>
        <SpaceBetween direction="horizontal" size="xs">
          <Button variant="primary" disabled={!route || pending} onClick={() => void exportConfig(false)}>{t("user.protocolConnect.download")}</Button>
          <Button disabled={!route || pending} onClick={() => void exportConfig(true)}>{t("user.protocolConnect.wireGuardQr")}</Button>
          <Button disabled={pending} onClick={() => setRemoving(device)}>{t("user.protocolConnect.remove")}</Button>
        </SpaceBetween>
        {route && <Box variant="small" color="text-body-secondary">{t("user.protocolConnect.wireGuardImport")}</Box>}
      </>}
      {route && <SpaceBetween size="xs">
        <FormField label={t("user.protocolConnect.deviceName")}>
          <Input value={name} onChange={({ detail }) => setName(detail.value)} disabled={pending} />
        </FormField>
        <Button disabled={!name.trim() || pending} onClick={() => void create()}>{t("user.protocolConnect.create")}</Button>
      </SpaceBetween>}
      <Modal header={t("user.protocolConnect.wireGuardQr")} visible={!!configQr} onDismiss={() => setConfigQr("")}>
        {configQr && <SpaceBetween size="m">
          <Box textAlign="center"><QRCodeSVG value={configQr} size={256} title={t("user.protocolConnect.wireGuardQr")} /></Box>
          <Box>{t("user.protocolConnect.wireGuardImport")}</Box>
        </SpaceBetween>}
      </Modal>
      <Modal header={t("user.protocolConnect.remove")} visible={!!removing} onDismiss={() => !pending && setRemoving(undefined)}
        footer={<Box float="right"><SpaceBetween direction="horizontal" size="xs">
          <Button disabled={pending} onClick={() => setRemoving(undefined)}>{t("common.cancel")}</Button>
          <Button variant="primary" loading={pending} onClick={() => void remove()}>{t("user.protocolConnect.remove")}</Button>
        </SpaceBetween></Box>}
      >{t("user.protocolConnect.removePrompt", { name: removing?.name })}</Modal>
    </SpaceBetween>
  );
}

export default function ProtocolConnect({ accountUrl }: { accountUrl: string }) {
  const { t } = useTranslation();
  const options = useUserResource(userApi.listConnectionOptions);
  const [app, setApp] = useState<string>();
  const apps = [{ value: "wireguard", label: "WireGuard" }, { value: "hysteria2", label: "sing-box (Hysteria2)" }];
  const hysteriaUrl = new URL(accountUrl);
  hysteriaUrl.pathname += "/sing-box";
  hysteriaUrl.searchParams.set("protocol", "hysteria2");

  return <Container header={<Header variant="h2" actions={
    <Button onClick={options.refresh} loading={options.loading}>{t("user.protocolConnect.refresh")}</Button>
  }>{t("user.protocolConnect.title")}</Header>}>
    {options.error ? <Alert type="error">{t("user.protocolConnect.loadError")}</Alert> : !options.data ? <Spinner /> : (
      <SpaceBetween size="m">
        <FormField label={t("user.protocolConnect.app")}>
          <Select selectedOption={apps.find((item) => item.value === app) ?? null} options={apps}
            placeholder={t("user.protocolConnect.chooseApp")} onChange={({ detail }) => setApp(detail.selectedOption.value)} />
        </FormField>
        {app === "wireguard" && <WireGuardConnect routes={options.data.wireguard} refresh={options.refresh} />}
        {app === "hysteria2" && (options.data.hysteria2 ? (
          <SpaceBetween size="m">
            <FormField label={t("user.protocolConnect.singBoxUrl")} description={t("user.protocolConnect.singBoxImport")}>
              <Input value={hysteriaUrl.href} readOnly ariaLabel={t("user.protocolConnect.singBoxUrl")} />
            </FormField>
            <CopyToClipboard textToCopy={hysteriaUrl.href} copyButtonText={t("user.dashboard.copyUrl")}
              copySuccessText={t("common.copied")} copyErrorText={t("user.dashboard.copyError")} />
          </SpaceBetween>
        ) : <Alert>{t("user.protocolConnect.unavailable")}</Alert>)}
      </SpaceBetween>
    )}
  </Container>;
}
