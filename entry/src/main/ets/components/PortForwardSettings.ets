import { common } from '@kit.AbilityKit';
import {
  PORT_FORWARD_DEFAULT_SSH_PORT,
  PORT_FORWARD_MAX_RULES,
  PeerSummary,
  PortForwardBindAddr,
  PortForwardMode,
  PortForwardProtocol,
  PortForwardRule,
  PortForwardRuleStatus,
  PortForwardSnapshot,
  PortForwardSshAuthType,
  PortForwardSshSecret,
  PortForwardValidationError,
  emptyPortForwardSnapshot,
  resolvePortForwardMode,
  stripPortForwardRuntimeSecrets,
  validatePortForwardRule
} from '@tailscale/common';
import { APP_BACKGROUND_EVENT, APP_FOREGROUND_EVENT } from '../services/AppLifecycleEvents';
import { formatPeerDisplayName, selectPrimaryTailscaleAddress } from '../services/PeerIntegrationController';
import { PortForwardCredentialVault } from '../services/PortForwardCredentialVault';
import { PortForwardService } from '../services/PortForwardService';
import { LightAppearance } from './LightAppearance';
import { ResponsiveLayout } from './ResponsiveLayout';
import { UiTokens } from './UiTokens';

type SecretValidationError = '' | 'password_required' | 'key_required';

function portForwardValidationErrorResource(error: PortForwardValidationError): Resource | undefined {
  switch (error) {
    case 'invalid_local_port':
      return $r('app.string.port_forward_error_invalid_local_port');
    case 'invalid_target_host':
      return $r('app.string.port_forward_error_invalid_target_host');
    case 'invalid_target_port':
      return $r('app.string.port_forward_error_invalid_target_port');
    case 'port_conflict':
      return $r('app.string.port_forward_error_port_conflict');
    case 'too_many_rules':
      return $r('app.string.port_forward_error_too_many_rules');
    case 'invalid_ssh_host':
      return $r('app.string.port_forward_error_invalid_ssh_host');
    case 'invalid_ssh_port':
      return $r('app.string.port_forward_error_invalid_ssh_port');
    case 'invalid_ssh_user':
      return $r('app.string.port_forward_error_invalid_ssh_user');
    default:
      return undefined;
  }
}

@CustomDialog
struct PortForwardRuleDialog {
  controller?: CustomDialogController;
  isEditing: boolean = false;
  initialRule: PortForwardRule = {
    id: '',
    name: '',
    mode: 'direct',
    protocol: 'tcp',
    bindAddr: '127.0.0.1',
    localPort: 8080,
    targetHost: '',
    targetPort: 80,
    enabled: true
  };
  initialHasStoredSecret: boolean = false;
  existingRules: PortForwardRule[] = [];
  peers: PeerSummary[] = [];
  glowLevel: number = 3;
  onSave: (rule: PortForwardRule, secret: PortForwardSshSecret | null, preserveExistingSecret: boolean) => void =
    (_rule: PortForwardRule, _secret: PortForwardSshSecret | null, _preserve: boolean) => {};

  @State private nameInput: string = '';
  @State private mode: PortForwardMode = 'direct';
  @State private protocol: PortForwardProtocol = 'tcp';
  @State private localPortInput: string = '';
  @State private targetHostInput: string = '';
  @State private targetPortInput: string = '';
  @State private allowLan: boolean = false;
  @State private sshHostInput: string = '';
  @State private sshPortInput: string = '22';
  @State private sshUserInput: string = '';
  @State private sshAuthType: PortForwardSshAuthType = 'tailscale';
  @State private sshPasswordInput: string = '';
  @State private sshPrivateKeyInput: string = '';
  @State private sshPassphraseInput: string = '';
  @State private validationError: PortForwardValidationError = '';
  @State private secretError: SecretValidationError = '';

  aboutToAppear(): void {
    this.nameInput = this.initialRule.name;
    this.mode = resolvePortForwardMode(this.initialRule.mode);
    this.protocol = this.mode === 'ssh' ? 'tcp' : this.initialRule.protocol;
    this.localPortInput = this.initialRule.localPort > 0 ? this.initialRule.localPort.toString() : '';
    this.targetHostInput = this.initialRule.targetHost;
    this.targetPortInput = this.initialRule.targetPort > 0 ? this.initialRule.targetPort.toString() : '';
    this.allowLan = this.initialRule.bindAddr === '0.0.0.0';
    this.sshHostInput = this.initialRule.sshHost ?? '';
    this.sshPortInput = this.initialRule.sshPort !== undefined && this.initialRule.sshPort > 0 ?
      this.initialRule.sshPort.toString() : PORT_FORWARD_DEFAULT_SSH_PORT.toString();
    this.sshUserInput = this.initialRule.sshUser ?? '';
    this.sshAuthType = this.initialRule.sshAuthType ?? 'tailscale';
    this.sshPasswordInput = '';
    this.sshPrivateKeyInput = '';
    this.sshPassphraseInput = '';
    this.validationError = '';
    this.secretError = '';
  }

  aboutToDisappear(): void {
    this.sshPasswordInput = '';
    this.sshPrivateKeyInput = '';
    this.sshPassphraseInput = '';
  }

  private peerChoices(): PeerSummary[] {
    return this.peers.filter((peer: PeerSummary) =>
      selectPrimaryTailscaleAddress(peer.addresses).length > 0).slice(0, 8);
  }

  private canPreserveStoredSecret(): boolean {
    return this.isEditing &&
      this.initialHasStoredSecret &&
      this.initialRule.sshAuthType === this.sshAuthType;
  }

  private validationErrorResource(): Resource | undefined {
    if (this.secretError === 'password_required') {
      return $r('app.string.port_forward_error_ssh_password_required');
    }
    if (this.secretError === 'key_required') {
      return $r('app.string.port_forward_error_ssh_key_required');
    }
    return portForwardValidationErrorResource(this.validationError);
  }

  private clearErrors(): void {
    this.validationError = '';
    this.secretError = '';
  }

  private submit(): void {
    const localPort: number = Number(this.localPortInput.trim());
    const targetPort: number = Number(this.targetPortInput.trim());
    const bindAddr: PortForwardBindAddr = this.allowLan ? '0.0.0.0' : '127.0.0.1';
    const rawSshPortText: string = this.sshPortInput.trim();
    const parsedSshPort: number = rawSshPortText.length === 0 ?
      PORT_FORWARD_DEFAULT_SSH_PORT : Number(rawSshPortText);
    const effectiveProtocol: PortForwardProtocol = this.mode === 'ssh' ? 'tcp' : this.protocol;

    const candidate: PortForwardRule = {
      id: this.initialRule.id.length > 0 ? this.initialRule.id : PortForwardService.createRuleId(),
      name: this.nameInput.trim().slice(0, 64),
      mode: this.mode,
      protocol: effectiveProtocol,
      bindAddr: bindAddr,
      localPort: Number.isFinite(localPort) ? Math.floor(localPort) : 0,
      targetHost: this.targetHostInput.trim(),
      targetPort: Number.isFinite(targetPort) ? Math.floor(targetPort) : 0,
      enabled: this.initialRule.enabled
    };
    if (this.mode === 'ssh') {
      candidate.sshHost = this.sshHostInput.trim();
      candidate.sshPort = Number.isFinite(parsedSshPort) ? Math.floor(parsedSshPort) : 0;
      candidate.sshUser = this.sshUserInput.trim();
      candidate.sshAuthType = this.sshAuthType;
    }

    const error: PortForwardValidationError = validatePortForwardRule(candidate, this.existingRules);
    if (error !== '') {
      this.validationError = error;
      this.secretError = '';
      return;
    }

    let secretToSave: PortForwardSshSecret | null = null;
    let preserveExistingSecret: boolean = false;
    if (this.mode === 'ssh') {
      if (this.sshAuthType === 'password') {
        if (this.sshPasswordInput.length > 0) {
          secretToSave = { password: this.sshPasswordInput };
        } else if (this.canPreserveStoredSecret()) {
          preserveExistingSecret = true;
        } else {
          this.secretError = 'password_required';
          return;
        }
      } else if (this.sshAuthType === 'key') {
        if (this.sshPrivateKeyInput.trim().length > 0) {
          secretToSave = {
            privateKey: this.sshPrivateKeyInput.trim(),
            passphrase: this.sshPassphraseInput.length > 0 ? this.sshPassphraseInput : undefined
          };
        } else if (this.canPreserveStoredSecret()) {
          preserveExistingSecret = true;
          if (this.sshPassphraseInput.length > 0) {
            secretToSave = { passphrase: this.sshPassphraseInput };
          }
        } else {
          this.secretError = 'key_required';
          return;
        }
      }
    }

    this.sshPasswordInput = '';
    this.sshPrivateKeyInput = '';
    this.sshPassphraseInput = '';
    this.onSave(stripPortForwardRuntimeSecrets(candidate), secretToSave, preserveExistingSecret);
    this.controller?.close();
  }

  build() {
    Column({ space: 12 }) {
      Row() {
        Text(this.isEditing ?
          $r('app.string.port_forward_dialog_edit_title') : $r('app.string.port_forward_dialog_add_title'))
          .fontSize(UiTokens.SECTION_TITLE_SIZE)
          .fontWeight(FontWeight.Medium)
          .fontColor($r('sys.color.font_primary'))
          .layoutWeight(1)
        Button({ type: ButtonType.Circle, stateEffect: true,
          buttonStyle: ButtonStyleMode.TEXTUAL, controlSize: ControlSize.SMALL }) {
          SymbolGlyph($r('sys.symbol.xmark'))
            .fontSize(18)
            .fontColor([$r('sys.color.icon_secondary')])
        }
        .width(36)
        .height(36)
        .id('port-forward-dialog-close')
        .onClick(() => this.controller?.close())
      }
      .width('100%')
      .padding({ left: UiTokens.CARD_PADDING, right: 12 })

      Scroll() {
        Column({ space: 12 }) {
          Column({ space: 6 }) {
            Text($r('app.string.port_forward_field_name'))
              .fontSize(UiTokens.CAPTION_SIZE)
              .fontColor($r('sys.color.font_secondary'))
              .width('100%')
            TextInput({
              text: this.nameInput,
              placeholder: $r('app.string.port_forward_field_name_placeholder')
            })
              .id('port-forward-input-name')
              .height(42)
              .padding({ left: 12, right: 12 })
              .fontSize(15)
              .fontColor($r('sys.color.font_primary'))
              .placeholderColor($r('sys.color.font_secondary'))
              .backgroundColor($r('sys.color.comp_background_tertiary'))
              .borderRadius(UiTokens.INSET_RADIUS)
              .onChange((value: string) => {
                this.nameInput = value;
              })
          }
          .width('100%')

          Column({ space: 6 }) {
            Text($r('app.string.port_forward_field_mode'))
              .fontSize(UiTokens.CAPTION_SIZE)
              .fontColor($r('sys.color.font_secondary'))
              .width('100%')
            Row({ space: 8 }) {
              Button($r('app.string.port_forward_mode_direct'), {
                type: ButtonType.ROUNDED_RECTANGLE,
                stateEffect: true,
                buttonStyle: ButtonStyleMode.NORMAL,
                controlSize: ControlSize.SMALL
              })
                .id('port-forward-mode-direct')
                .layoutWeight(1)
                .height(38)
                .backgroundColor(this.mode === 'direct' ?
                  $r('app.color.selection_background') : $r('sys.color.comp_background_tertiary'))
                .fontColor(this.mode === 'direct' ?
                  $r('app.color.selection_foreground') : $r('sys.color.font_primary'))
                .onClick(() => {
                  this.mode = 'direct';
                  this.clearErrors();
                })
              Button($r('app.string.port_forward_mode_ssh'), {
                type: ButtonType.ROUNDED_RECTANGLE,
                stateEffect: true,
                buttonStyle: ButtonStyleMode.NORMAL,
                controlSize: ControlSize.SMALL
              })
                .id('port-forward-mode-ssh')
                .layoutWeight(1)
                .height(38)
                .backgroundColor(this.mode === 'ssh' ?
                  $r('app.color.selection_background') : $r('sys.color.comp_background_tertiary'))
                .fontColor(this.mode === 'ssh' ?
                  $r('app.color.selection_foreground') : $r('sys.color.font_primary'))
                .onClick(() => {
                  this.mode = 'ssh';
                  this.protocol = 'tcp';
                  if (this.targetHostInput.trim().length === 0) {
                    this.targetHostInput = '127.0.0.1';
                  }
                  this.clearErrors();
                })
            }
            .width('100%')
          }
          .width('100%')

          if (this.mode === 'direct') {
            Column({ space: 6 }) {
              Text($r('app.string.port_forward_field_protocol'))
                .fontSize(UiTokens.CAPTION_SIZE)
                .fontColor($r('sys.color.font_secondary'))
                .width('100%')
              Row({ space: 8 }) {
                Button('TCP', {
                  type: ButtonType.ROUNDED_RECTANGLE,
                  stateEffect: true,
                  buttonStyle: ButtonStyleMode.NORMAL,
                  controlSize: ControlSize.SMALL
                })
                  .id('port-forward-proto-tcp')
                  .layoutWeight(1)
                  .height(38)
                  .backgroundColor(this.protocol === 'tcp' ?
                    $r('app.color.selection_background') : $r('sys.color.comp_background_tertiary'))
                  .fontColor(this.protocol === 'tcp' ?
                    $r('app.color.selection_foreground') : $r('sys.color.font_primary'))
                  .onClick(() => {
                    this.protocol = 'tcp';
                    this.clearErrors();
                  })
                Button('UDP', {
                  type: ButtonType.ROUNDED_RECTANGLE,
                  stateEffect: true,
                  buttonStyle: ButtonStyleMode.NORMAL,
                  controlSize: ControlSize.SMALL
                })
                  .id('port-forward-proto-udp')
                  .layoutWeight(1)
                  .height(38)
                  .backgroundColor(this.protocol === 'udp' ?
                    $r('app.color.selection_background') : $r('sys.color.comp_background_tertiary'))
                  .fontColor(this.protocol === 'udp' ?
                    $r('app.color.selection_foreground') : $r('sys.color.font_primary'))
                  .onClick(() => {
                    this.protocol = 'udp';
                    this.clearErrors();
                  })
              }
              .width('100%')
            }
            .width('100%')
          }

          Column({ space: 6 }) {
            Text($r('app.string.port_forward_field_local_port'))
              .fontSize(UiTokens.CAPTION_SIZE)
              .fontColor($r('sys.color.font_secondary'))
              .width('100%')
            TextInput({
              text: this.localPortInput,
              placeholder: $r('app.string.port_forward_field_local_port_placeholder')
            })
              .id('port-forward-input-local-port')
              .type(InputType.Number)
              .height(42)
              .padding({ left: 12, right: 12 })
              .fontSize(15)
              .fontColor($r('sys.color.font_primary'))
              .placeholderColor($r('sys.color.font_secondary'))
              .backgroundColor($r('sys.color.comp_background_tertiary'))
              .borderRadius(UiTokens.INSET_RADIUS)
              .onChange((value: string) => {
                this.localPortInput = value.replace(/[^0-9]/g, '');
                this.clearErrors();
              })
          }
          .width('100%')

          if (this.peerChoices().length > 0) {
            Column({ space: 6 }) {
              Text($r('app.string.port_forward_field_peer_quick_pick'))
                .fontSize(UiTokens.CAPTION_SIZE)
                .fontColor($r('sys.color.font_secondary'))
                .width('100%')
              Flex({ wrap: FlexWrap.Wrap }) {
                ForEach(this.peerChoices(), (peer: PeerSummary) => {
                  Button(formatPeerDisplayName(peer.name), {
                    type: ButtonType.Capsule,
                    stateEffect: true,
                    buttonStyle: ButtonStyleMode.NORMAL,
                    controlSize: ControlSize.SMALL
                  })
                    .height(30)
                    .padding({ left: 10, right: 10 })
                    .margin({ right: 6, bottom: 6 })
                    .backgroundColor(
                      (this.mode === 'ssh' ? this.sshHostInput : this.targetHostInput) ===
                        selectPrimaryTailscaleAddress(peer.addresses) ?
                        $r('app.color.selection_background') : $r('sys.color.comp_background_tertiary'))
                    .fontColor(
                      (this.mode === 'ssh' ? this.sshHostInput : this.targetHostInput) ===
                        selectPrimaryTailscaleAddress(peer.addresses) ?
                        $r('app.color.selection_foreground') : $r('sys.color.font_primary'))
                    .onClick(() => {
                      const addr: string = selectPrimaryTailscaleAddress(peer.addresses);
                      if (addr.length > 0) {
                        if (this.mode === 'ssh') {
                          this.sshHostInput = addr;
                          if (this.targetHostInput.trim().length === 0) {
                            this.targetHostInput = '127.0.0.1';
                          }
                        } else {
                          this.targetHostInput = addr;
                        }
                        this.clearErrors();
                      }
                    })
                }, (peer: PeerSummary) => peer.key)
              }
              .width('100%')
            }
            .width('100%')
          }

          if (this.mode === 'ssh') {
            Row({ space: 8 }) {
              Column({ space: 6 }) {
                Text($r('app.string.port_forward_field_ssh_host'))
                  .fontSize(UiTokens.CAPTION_SIZE)
                  .fontColor($r('sys.color.font_secondary'))
                  .width('100%')
                TextInput({
                  text: this.sshHostInput,
                  placeholder: $r('app.string.port_forward_field_ssh_host_placeholder')
                })
                  .id('port-forward-input-ssh-host')
                  .height(42)
                  .padding({ left: 12, right: 12 })
                  .fontSize(15)
                  .fontColor($r('sys.color.font_primary'))
                  .placeholderColor($r('sys.color.font_secondary'))
                  .backgroundColor($r('sys.color.comp_background_tertiary'))
                  .borderRadius(UiTokens.INSET_RADIUS)
                  .onChange((value: string) => {
                    this.sshHostInput = value;
                    this.clearErrors();
                  })
              }
              .layoutWeight(3)

              Column({ space: 6 }) {
                Text($r('app.string.port_forward_field_ssh_port'))
                  .fontSize(UiTokens.CAPTION_SIZE)
                  .fontColor($r('sys.color.font_secondary'))
                  .width('100%')
                TextInput({
                  text: this.sshPortInput,
                  placeholder: $r('app.string.port_forward_field_ssh_port_placeholder')
                })
                  .id('port-forward-input-ssh-port')
                  .type(InputType.Number)
                  .height(42)
                  .padding({ left: 12, right: 12 })
                  .fontSize(15)
                  .fontColor($r('sys.color.font_primary'))
                  .placeholderColor($r('sys.color.font_secondary'))
                  .backgroundColor($r('sys.color.comp_background_tertiary'))
                  .borderRadius(UiTokens.INSET_RADIUS)
                  .onChange((value: string) => {
                    this.sshPortInput = value.replace(/[^0-9]/g, '');
                    this.clearErrors();
                  })
              }
              .layoutWeight(1)
            }
            .width('100%')

            Column({ space: 6 }) {
              Text($r('app.string.port_forward_field_ssh_user'))
                .fontSize(UiTokens.CAPTION_SIZE)
                .fontColor($r('sys.color.font_secondary'))
                .width('100%')
              TextInput({
                text: this.sshUserInput,
                placeholder: $r('app.string.port_forward_field_ssh_user_placeholder')
              })
                .id('port-forward-input-ssh-user')
                .height(42)
                .padding({ left: 12, right: 12 })
                .fontSize(15)
                .fontColor($r('sys.color.font_primary'))
                .placeholderColor($r('sys.color.font_secondary'))
                .backgroundColor($r('sys.color.comp_background_tertiary'))
                .borderRadius(UiTokens.INSET_RADIUS)
                .onChange((value: string) => {
                  this.sshUserInput = value;
                  this.clearErrors();
                })
            }
            .width('100%')

            Column({ space: 6 }) {
              Text($r('app.string.port_forward_field_ssh_auth'))
                .fontSize(UiTokens.CAPTION_SIZE)
                .fontColor($r('sys.color.font_secondary'))
                .width('100%')
              Row({ space: 6 }) {
                Button($r('app.string.port_forward_ssh_auth_tailscale'), {
                  type: ButtonType.ROUNDED_RECTANGLE,
                  stateEffect: true,
                  buttonStyle: ButtonStyleMode.NORMAL,
                  controlSize: ControlSize.SMALL
                })
                  .id('port-forward-ssh-auth-tailscale')
                  .layoutWeight(1)
                  .height(36)
                  .backgroundColor(this.sshAuthType === 'tailscale' ?
                    $r('app.color.selection_background') : $r('sys.color.comp_background_tertiary'))
                  .fontColor(this.sshAuthType === 'tailscale' ?
                    $r('app.color.selection_foreground') : $r('sys.color.font_primary'))
                  .onClick(() => {
                    this.sshAuthType = 'tailscale';
                    this.clearErrors();
                  })
                Button($r('app.string.port_forward_ssh_auth_key'), {
                  type: ButtonType.ROUNDED_RECTANGLE,
                  stateEffect: true,
                  buttonStyle: ButtonStyleMode.NORMAL,
                  controlSize: ControlSize.SMALL
                })
                  .id('port-forward-ssh-auth-key')
                  .layoutWeight(1)
                  .height(36)
                  .backgroundColor(this.sshAuthType === 'key' ?
                    $r('app.color.selection_background') : $r('sys.color.comp_background_tertiary'))
                  .fontColor(this.sshAuthType === 'key' ?
                    $r('app.color.selection_foreground') : $r('sys.color.font_primary'))
                  .onClick(() => {
                    this.sshAuthType = 'key';
                    this.clearErrors();
                  })
                Button($r('app.string.port_forward_ssh_auth_password'), {
                  type: ButtonType.ROUNDED_RECTANGLE,
                  stateEffect: true,
                  buttonStyle: ButtonStyleMode.NORMAL,
                  controlSize: ControlSize.SMALL
                })
                  .id('port-forward-ssh-auth-password')
                  .layoutWeight(1)
                  .height(36)
                  .backgroundColor(this.sshAuthType === 'password' ?
                    $r('app.color.selection_background') : $r('sys.color.comp_background_tertiary'))
                  .fontColor(this.sshAuthType === 'password' ?
                    $r('app.color.selection_foreground') : $r('sys.color.font_primary'))
                  .onClick(() => {
                    this.sshAuthType = 'password';
                    this.clearErrors();
                  })
              }
              .width('100%')
            }
            .width('100%')

            if (this.sshAuthType === 'password') {
              Column({ space: 6 }) {
                Text($r('app.string.port_forward_field_ssh_password'))
                  .fontSize(UiTokens.CAPTION_SIZE)
                  .fontColor($r('sys.color.font_secondary'))
                  .width('100%')
                TextInput({
                  text: this.sshPasswordInput,
                  placeholder: this.canPreserveStoredSecret() ?
                    $r('app.string.port_forward_field_ssh_password_saved_placeholder') :
                    $r('app.string.port_forward_field_ssh_password_placeholder')
                })
                  .id('port-forward-input-ssh-password')
                  .type(InputType.Password)
                  .enableAutoFill(false)
                  .copyOption(CopyOptions.None)
                  .height(42)
                  .padding({ left: 12, right: 12 })
                  .fontSize(15)
                  .fontColor($r('sys.color.font_primary'))
                  .placeholderColor($r('sys.color.font_secondary'))
                  .backgroundColor($r('sys.color.comp_background_tertiary'))
                  .borderRadius(UiTokens.INSET_RADIUS)
                  .onChange((value: string) => {
                    this.sshPasswordInput = value;
                    this.clearErrors();
                  })
                Text($r('app.string.port_forward_ssh_vault_hint'))
                  .fontSize(11)
                  .fontColor($r('sys.color.font_secondary'))
                  .width('100%')
              }
              .width('100%')
            }

            if (this.sshAuthType === 'key') {
              Column({ space: 6 }) {
                Text($r('app.string.port_forward_field_ssh_private_key'))
                  .fontSize(UiTokens.CAPTION_SIZE)
                  .fontColor($r('sys.color.font_secondary'))
                  .width('100%')
                TextArea({
                  text: this.sshPrivateKeyInput,
                  placeholder: this.canPreserveStoredSecret() ?
                    $r('app.string.port_forward_field_ssh_private_key_saved_placeholder') :
                    $r('app.string.port_forward_field_ssh_private_key_placeholder')
                })
                  .id('port-forward-input-ssh-key')
                  .enableAutoFill(false)
                  .copyOption(CopyOptions.None)
                  .height(92)
                  .padding({ left: 12, right: 12, top: 8, bottom: 8 })
                  .fontSize(12)
                  .fontFamily('monospace')
                  .fontColor($r('sys.color.font_primary'))
                  .placeholderColor($r('sys.color.font_secondary'))
                  .backgroundColor($r('sys.color.comp_background_tertiary'))
                  .borderRadius(UiTokens.INSET_RADIUS)
                  .onChange((value: string) => {
                    this.sshPrivateKeyInput = value;
                    this.clearErrors();
                  })

                Text($r('app.string.port_forward_field_ssh_passphrase'))
                  .fontSize(UiTokens.CAPTION_SIZE)
                  .fontColor($r('sys.color.font_secondary'))
                  .width('100%')
                TextInput({
                  text: this.sshPassphraseInput,
                  placeholder: $r('app.string.port_forward_field_ssh_passphrase_placeholder')
                })
                  .id('port-forward-input-ssh-passphrase')
                  .type(InputType.Password)
                  .enableAutoFill(false)
                  .copyOption(CopyOptions.None)
                  .height(42)
                  .padding({ left: 12, right: 12 })
                  .fontSize(15)
                  .fontColor($r('sys.color.font_primary'))
                  .placeholderColor($r('sys.color.font_secondary'))
                  .backgroundColor($r('sys.color.comp_background_tertiary'))
                  .borderRadius(UiTokens.INSET_RADIUS)
                  .onChange((value: string) => {
                    this.sshPassphraseInput = value;
                    this.clearErrors();
                  })
                Text($r('app.string.port_forward_ssh_vault_hint'))
                  .fontSize(11)
                  .fontColor($r('sys.color.font_secondary'))
                  .width('100%')
              }
              .width('100%')
            }
          }

          Column({ space: 6 }) {
            Text(this.mode === 'ssh' ?
              $r('app.string.port_forward_ssh_target_host_label') :
              $r('app.string.port_forward_field_target_host'))
              .fontSize(UiTokens.CAPTION_SIZE)
              .fontColor($r('sys.color.font_secondary'))
              .width('100%')
            TextInput({
              text: this.targetHostInput,
              placeholder: this.mode === 'ssh' ?
                $r('app.string.port_forward_ssh_target_host_placeholder') :
                $r('app.string.port_forward_field_target_host_placeholder')
            })
              .id('port-forward-input-target-host')
              .height(42)
              .padding({ left: 12, right: 12 })
              .fontSize(15)
              .fontColor($r('sys.color.font_primary'))
              .placeholderColor($r('sys.color.font_secondary'))
              .backgroundColor($r('sys.color.comp_background_tertiary'))
              .borderRadius(UiTokens.INSET_RADIUS)
              .onChange((value: string) => {
                this.targetHostInput = value;
                this.clearErrors();
              })
          }
          .width('100%')

          Column({ space: 6 }) {
            Text($r('app.string.port_forward_field_target_port'))
              .fontSize(UiTokens.CAPTION_SIZE)
              .fontColor($r('sys.color.font_secondary'))
              .width('100%')
            TextInput({
              text: this.targetPortInput,
              placeholder: $r('app.string.port_forward_field_target_port_placeholder')
            })
              .id('port-forward-input-target-port')
              .type(InputType.Number)
              .height(42)
              .padding({ left: 12, right: 12 })
              .fontSize(15)
              .fontColor($r('sys.color.font_primary'))
              .placeholderColor($r('sys.color.font_secondary'))
              .backgroundColor($r('sys.color.comp_background_tertiary'))
              .borderRadius(UiTokens.INSET_RADIUS)
              .onChange((value: string) => {
                this.targetPortInput = value.replace(/[^0-9]/g, '');
                this.clearErrors();
              })
          }
          .width('100%')

          Row({ space: 12 }) {
            Column({ space: 2 }) {
              Text($r('app.string.port_forward_field_allow_lan'))
                .fontSize(UiTokens.BODY_SIZE)
                .fontColor($r('sys.color.font_primary'))
              Text($r('app.string.port_forward_field_allow_lan_desc'))
                .fontSize(UiTokens.CAPTION_SIZE)
                .fontColor($r('sys.color.font_secondary'))
            }
            .alignItems(HorizontalAlign.Start)
            .layoutWeight(1)

            Toggle({ type: ToggleType.Switch, isOn: this.allowLan })
              .selectedColor($r('app.color.emphasize'))
              .systemMaterial(LightAppearance.control(this.glowLevel))
              .id('port-forward-allow-lan-toggle')
              .onChange((value: boolean) => {
                this.allowLan = value;
              })
          }
          .width('100%')
          .padding({ top: 4, bottom: 4 })

          if (this.validationErrorResource() !== undefined) {
            Text(this.validationErrorResource() as Resource)
              .fontSize(UiTokens.CAPTION_SIZE)
              .fontColor($r('app.color.status_error'))
              .width('100%')
              .id('port-forward-dialog-error')
          }
        }
        .width('100%')
        .padding({ left: UiTokens.CARD_PADDING, right: UiTokens.CARD_PADDING })
      }
      .width('100%')
      .layoutWeight(1)

      Row({ space: 10 }) {
        Button($r('app.string.port_forward_cancel_action'), {
          type: ButtonType.ROUNDED_RECTANGLE,
          stateEffect: true,
          buttonStyle: ButtonStyleMode.NORMAL
        })
          .layoutWeight(1)
          .height(UiTokens.ACTION_HEIGHT)
          .backgroundColor($r('sys.color.comp_background_tertiary'))
          .fontColor($r('sys.color.font_primary'))
          .onClick(() => this.controller?.close())
        Button($r('app.string.port_forward_save_action'), {
          type: ButtonType.ROUNDED_RECTANGLE,
          stateEffect: true,
          buttonStyle: ButtonStyleMode.EMPHASIZED
        })
          .id('port-forward-dialog-save')
          .layoutWeight(1)
          .height(UiTokens.ACTION_HEIGHT)
          .backgroundColor($r('app.color.selection_background'))
          .fontColor($r('app.color.selection_foreground'))
          .onClick(() => this.submit())
      }
      .width('100%')
      .padding({ left: UiTokens.CARD_PADDING, right: UiTokens.CARD_PADDING })
    }
    .width('100%')
    .height('100%')
    .constraintSize({ maxWidth: 520 })
    .padding({ top: 18, bottom: 16 })
    .clip(true)
    .id('port-forward-rule-dialog')
  }
}

@Component
export struct PortForwardSettings {
  contentScroller: Scroller = new Scroller();
  @Prop contentMargin: number = 16;
  @Prop bottomInset: number = 120;
  @Prop glowLevel: number = 3;
  @Prop canvasBackground: ResourceColor = $r('sys.color.background_secondary');
  @Prop groupBackground: ResourceColor = $r('sys.color.comp_background_primary');
  @Prop @Watch('onVpnConnectedChanged') vpnConnected: boolean = false;
  @Prop @Watch('onPageActiveChanged') pageActive: boolean = true;
  @Prop @Watch('onAppLockRequiredChanged') appLockRequired: boolean = false;
  @Prop peers: PeerSummary[] = [];
  onCopyAddress: (address: string) => void = (_address: string) => {};
  onRuleCountChanged: (enabledCount: number, totalCount: number) => void = (_count: number, _total: number) => {};
  onDialogVisibilityChanged: (visible: boolean) => void = (_visible: boolean) => {};

  @State private rules: PortForwardRule[] = [];
  @State private savedSecretIds: string[] = [];
  @State private statusSnapshot: PortForwardSnapshot = emptyPortForwardSnapshot();
  @State private busy: boolean = false;
  @State private saveErrorVisible: boolean = false;
  @State private toggleValidationError: PortForwardValidationError = '';
  private readonly toggleSnapRevisions: Map<string, number> = new Map<string, number>();
  private statusTimer: number = -1;
  private ruleDialogController?: CustomDialogController;
  private activeComponent: boolean = false;
  private appInBackground: boolean = false;
  private refreshInFlight: boolean = false;
  private statusEpoch: number = 0;
  private readonly appBackgroundListener: () => void = () => {
    this.appInBackground = true;
    this.stopPolling();
    this.closeRuleDialog();
  };
  private readonly appForegroundListener: () => void = () => {
    this.appInBackground = false;
    this.syncPollingState();
    if (this.shouldPollStatus()) {
      void this.refreshStatus();
    }
  };

  aboutToAppear(): void {
    this.activeComponent = true;
    this.appInBackground = false;
    try {
      const context = this.getUIContext().getHostContext() as common.UIAbilityContext;
      context.eventHub.on(APP_BACKGROUND_EVENT, this.appBackgroundListener);
      context.eventHub.on(APP_FOREGROUND_EVENT, this.appForegroundListener);
    } catch (_error) {}
    const filesDir: string = this.filesDir();
    this.rules = PortForwardService.loadRules(filesDir);
    this.savedSecretIds = Array.from(PortForwardCredentialVault.listSavedRuleIds(filesDir));
    this.notifyEnabledCount();
    this.statusSnapshot = this.vpnConnected ? PortForwardService.readCachedStatus(filesDir) : emptyPortForwardSnapshot();
    if (this.shouldPollStatus()) {
      void this.refreshStatus();
    }
    this.syncPollingState();
  }

  aboutToDisappear(): void {
    this.activeComponent = false;
    this.statusEpoch++;
    this.stopPolling();
    try {
      const context = this.getUIContext().getHostContext() as common.UIAbilityContext;
      context.eventHub.off(APP_BACKGROUND_EVENT, this.appBackgroundListener);
      context.eventHub.off(APP_FOREGROUND_EVENT, this.appForegroundListener);
    } catch (_error) {}
    this.closeRuleDialog();
  }

  private closeRuleDialog(): void {
    const hadDialog: boolean = this.ruleDialogController !== undefined;
    this.ruleDialogController?.close();
    this.ruleDialogController = undefined;
    if (hadDialog) {
      this.onDialogVisibilityChanged(false);
    }
  }

  private shouldPollStatus(): boolean {
    return this.activeComponent && !this.appInBackground && this.pageActive && this.vpnConnected;
  }

  private syncPollingState(): void {
    if (this.shouldPollStatus()) {
      this.startPolling();
    } else {
      this.stopPolling();
    }
  }

  private onPageActiveChanged(): void {
    if (!this.activeComponent) {
      return;
    }
    this.syncPollingState();
    if (this.shouldPollStatus()) {
      void this.refreshStatus();
    }
  }

  private onAppLockRequiredChanged(): void {
    if (this.appLockRequired) {
      this.closeRuleDialog();
    }
  }

  private onVpnConnectedChanged(): void {
    if (!this.activeComponent) {
      return;
    }
    this.statusEpoch++;
    this.syncPollingState();
    if (this.vpnConnected) {
      void this.syncCurrentRules();
    } else {
      this.statusSnapshot = emptyPortForwardSnapshot();
    }
  }

  private filesDir(): string {
    try {
      const context = this.getUIContext().getHostContext() as common.UIAbilityContext;
      return context !== undefined && typeof context.filesDir === 'string' ? context.filesDir : '';
    } catch (_error) {
      return '';
    }
  }

  private startPolling(): void {
    if (this.statusTimer >= 0) {
      return;
    }
    this.statusTimer = setInterval(() => {
      if (this.shouldPollStatus() && !this.busy && !this.refreshInFlight) {
        void this.refreshStatus();
      }
    }, 2000);
  }

  private stopPolling(): void {
    if (this.statusTimer >= 0) {
      clearInterval(this.statusTimer);
      this.statusTimer = -1;
    }
  }

  private notifyEnabledCount(): void {
    const enabledCount: number = this.rules.filter((rule: PortForwardRule) => rule.enabled).length;
    this.onRuleCountChanged(enabledCount, this.rules.length);
  }

  private async refreshStatus(): Promise<void> {
    if (this.refreshInFlight || !this.vpnConnected) {
      return;
    }
    const filesDir: string = this.filesDir();
    if (filesDir.length === 0) {
      return;
    }
    const epoch: number = this.statusEpoch;
    this.refreshInFlight = true;
    try {
      const snapshot: PortForwardSnapshot = await PortForwardService.queryStatus(filesDir);
      if (this.activeComponent && this.vpnConnected && epoch === this.statusEpoch) {
        this.statusSnapshot = snapshot;
      }
    } finally {
      this.refreshInFlight = false;
    }
  }

  private async syncCurrentRules(): Promise<void> {
    const filesDir: string = this.filesDir();
    if (filesDir.length === 0) {
      return;
    }
    const epoch: number = ++this.statusEpoch;
    this.busy = true;
    try {
      const snapshot: PortForwardSnapshot = await PortForwardService.syncToExtension(filesDir, this.rules);
      if (this.activeComponent && this.vpnConnected && epoch === this.statusEpoch) {
        this.statusSnapshot = snapshot;
      }
    } finally {
      if (this.activeComponent) {
        this.busy = false;
      }
    }
  }

  private commitRules(nextRules: PortForwardRule[]): boolean {
    const filesDir: string = this.filesDir();
    if (filesDir.length === 0) {
      this.toggleValidationError = '';
      this.saveErrorVisible = true;
      return false;
    }
    if (!PortForwardService.saveRules(filesDir, nextRules)) {
      this.toggleValidationError = '';
      this.saveErrorVisible = true;
      return false;
    }
    this.saveErrorVisible = false;
    this.toggleValidationError = '';
    this.rules = nextRules;
    this.notifyEnabledCount();
    if (this.vpnConnected) {
      void this.syncCurrentRules();
    } else {
      this.statusEpoch++;
      this.statusSnapshot = emptyPortForwardSnapshot();
    }
    return true;
  }

  private bannerErrorResource(): Resource | undefined {
    if (this.toggleValidationError !== '') {
      return portForwardValidationErrorResource(this.toggleValidationError);
    }
    if (this.saveErrorVisible) {
      return $r('app.string.port_forward_error_save_failed');
    }
    return undefined;
  }

  private ruleForEachKey(rule: PortForwardRule): string {
    const snapRevision: number = this.toggleSnapRevisions.get(rule.id) ?? 0;
    return `${rule.id}:${rule.name}:${resolvePortForwardMode(rule.mode)}:${rule.enabled}:${rule.protocol}:${rule.bindAddr}:${rule.localPort}:${rule.targetHost}:${rule.targetPort}:${rule.sshHost ?? ''}:${rule.sshPort ?? 0}:${rule.sshUser ?? ''}:${rule.sshAuthType ?? ''}:${snapRevision}`;
  }

  private toggleRule(ruleId: string, enabled: boolean): void {
    if (this.busy) {
      return;
    }
    const index: number = this.rules.findIndex((item: PortForwardRule) => item.id === ruleId);
    if (index < 0 || this.rules[index].enabled === enabled) {
      return;
    }
    const existing: PortForwardRule = this.rules[index];
    const updated: PortForwardRule = stripPortForwardRuntimeSecrets(existing);
    updated.enabled = enabled;
    const validationError: PortForwardValidationError = enabled ?
      validatePortForwardRule(updated, this.rules) : '';
    if (validationError !== '') {
      this.saveErrorVisible = false;
      this.toggleValidationError = validationError;
      this.toggleSnapRevisions.set(ruleId, (this.toggleSnapRevisions.get(ruleId) ?? 0) + 1);
      // Advance only this rule's ForEach key so its Toggle snaps back to false without rebuilding sibling cards.
      this.rules = this.rules.slice();
      return;
    }
    const next: PortForwardRule[] = this.rules.slice();
    next[index] = updated;
    this.commitRules(next);
  }

  private openAddDialog(): void {
    if (this.busy || this.rules.length >= PORT_FORWARD_MAX_RULES) {
      return;
    }
    this.openRuleDialog(false, {
      id: PortForwardService.createRuleId(),
      name: '',
      mode: 'direct',
      protocol: 'tcp',
      bindAddr: '127.0.0.1',
      localPort: 8080,
      targetHost: '',
      targetPort: 80,
      enabled: true
    }, false);
  }

  private openEditDialog(rule: PortForwardRule): void {
    if (this.busy) {
      return;
    }
    const cleanRule: PortForwardRule = stripPortForwardRuntimeSecrets(rule);
    const hasSecret: boolean = this.savedSecretIds.includes(cleanRule.id) ||
      PortForwardCredentialVault.hasSecret(this.filesDir(), cleanRule.id);
    this.openRuleDialog(true, cleanRule, hasSecret);
  }

  private async saveRuleAndSecret(
    savedRule: PortForwardRule,
    secret: PortForwardSshSecret | null,
    preserveExistingSecret: boolean
  ): Promise<void> {
    const filesDir: string = this.filesDir();
    if (filesDir.length === 0) {
      if (this.activeComponent) {
        this.toggleValidationError = '';
        this.saveErrorVisible = true;
      }
      return;
    }
    if (this.activeComponent) {
      this.busy = true;
    }
    const clearStoredSecretAfterCommit: boolean = savedRule.mode !== 'ssh' || savedRule.sshAuthType === 'tailscale';
    try {
      if (!clearStoredSecretAfterCommit) {
        if (!preserveExistingSecret && secret !== null) {
          await PortForwardCredentialVault.saveSecret(filesDir, savedRule.id, secret);
        } else if (preserveExistingSecret && secret !== null && secret.passphrase !== undefined &&
          savedRule.sshAuthType === 'key') {
          const existing: PortForwardSshSecret | null =
            await PortForwardCredentialVault.loadSecret(filesDir, savedRule.id);
          if (existing === null || existing.privateKey === undefined || existing.privateKey.trim().length === 0) {
            throw new Error('missing_stored_key');
          }
          await PortForwardCredentialVault.saveSecret(filesDir, savedRule.id, {
            privateKey: existing.privateKey,
            passphrase: secret.passphrase
          });
        }
      }
    } catch (_err) {
      if (this.activeComponent) {
        this.toggleValidationError = '';
        this.saveErrorVisible = true;
        this.busy = false;
      }
      return;
    }
    if (!this.activeComponent) {
      return;
    }
    this.busy = false;
    const next: PortForwardRule[] = this.rules.slice();
    const idx: number = next.findIndex((item: PortForwardRule) => item.id === savedRule.id);
    if (idx >= 0) {
      next[idx] = savedRule;
    } else {
      next.push(savedRule);
    }
    if (!this.commitRules(next)) {
      return;
    }
    if (clearStoredSecretAfterCommit) {
      try {
        await PortForwardCredentialVault.deleteSecret(filesDir, savedRule.id);
      } catch (_err) {}
    }
    if (this.activeComponent) {
      this.savedSecretIds = Array.from(PortForwardCredentialVault.listSavedRuleIds(filesDir));
    }
  }

  private openRuleDialog(isEditing: boolean, initialRule: PortForwardRule, hasStoredSecret: boolean): void {
    this.closeRuleDialog();
    this.ruleDialogController = new CustomDialogController({
      builder: PortForwardRuleDialog({
        isEditing: isEditing,
        initialRule: initialRule,
        initialHasStoredSecret: hasStoredSecret,
        existingRules: this.rules,
        peers: this.peers,
        glowLevel: this.glowLevel,
        onSave: (savedRule: PortForwardRule, secret: PortForwardSshSecret | null, preserveExistingSecret: boolean) => {
          void this.saveRuleAndSecret(savedRule, secret, preserveExistingSecret);
        }
      }),
      alignment: DialogAlignment.Center,
      height: '86%',
      autoCancel: true,
      systemMaterial: LightAppearance.dialog(this.glowLevel),
      onDidDisappear: () => {
        this.ruleDialogController = undefined;
        this.onDialogVisibilityChanged(false);
      }
    });
    this.onDialogVisibilityChanged(true);
    this.ruleDialogController.open();
  }

  private deleteRuleAndSecret(ruleId: string): void {
    const filesDir: string = this.filesDir();
    const next: PortForwardRule[] = this.rules.filter((item: PortForwardRule) => item.id !== ruleId);
    this.toggleSnapRevisions.delete(ruleId);
    if (filesDir.length > 0) {
      void PortForwardCredentialVault.deleteSecret(filesDir, ruleId)
        .then(() => {
          if (this.activeComponent) {
            this.savedSecretIds = Array.from(PortForwardCredentialVault.listSavedRuleIds(filesDir));
          }
        })
        .catch(() => {});
    }
    this.commitRules(next);
  }

  private confirmDeleteRule(rule: PortForwardRule): void {
    if (this.busy) {
      return;
    }
    try {
      this.getUIContext().showAlertDialog({
        title: $r('app.string.port_forward_delete_confirm_title'),
        message: $r('app.string.port_forward_delete_confirm_message', rule.localPort),
        autoCancel: true,
        primaryButton: {
          value: $r('app.string.port_forward_cancel_action'),
          action: () => {}
        },
        secondaryButton: {
          value: $r('app.string.port_forward_delete_action'),
          fontColor: $r('app.color.account_action_destructive'),
          action: () => {
            this.deleteRuleAndSecret(rule.id);
          }
        }
      });
    } catch (_error) {
      this.deleteRuleAndSecret(rule.id);
    }
  }

  private statusForRule(ruleId: string): PortForwardRuleStatus | undefined {
    return this.statusSnapshot.rules.find((item: PortForwardRuleStatus) => item.id === ruleId);
  }

  private listeningCount(): number {
    return this.statusSnapshot.rules.filter((item: PortForwardRuleStatus) => item.state === 'listening').length;
  }

  private formatBytes(bytes: number): string {
    if (bytes >= 1024 * 1024 * 1024) {
      return `${(bytes / (1024 * 1024 * 1024)).toFixed(1)} GB`;
    }
    if (bytes >= 1024 * 1024) {
      return `${(bytes / (1024 * 1024)).toFixed(1)} MB`;
    }
    if (bytes >= 1024) {
      return `${(bytes / 1024).toFixed(1)} KB`;
    }
    return `${bytes} B`;
  }

  private ruleTitle(rule: PortForwardRule): string {
    if (rule.name.length > 0) {
      return rule.name;
    }
    return `${rule.targetHost}:${rule.targetPort}`;
  }

  private statusErrorResource(errorCode: string): Resource {
    if (errorCode === 'port_in_use') {
      return $r('app.string.port_forward_status_error_port_in_use');
    }
    if (errorCode === 'port_conflict') {
      return $r('app.string.port_forward_status_error_port_conflict');
    }
    if (errorCode === 'bind_failed') {
      return $r('app.string.port_forward_status_error_bind_failed');
    }
    if (errorCode === 'ssh_auth_failed') {
      return $r('app.string.port_forward_status_error_ssh_auth_failed');
    }
    if (errorCode === 'ssh_unreachable') {
      return $r('app.string.port_forward_status_error_ssh_unreachable');
    }
    if (errorCode === 'remote_refused') {
      return $r('app.string.port_forward_status_error_remote_refused');
    }
    if (errorCode === 'ssh_key_invalid') {
      return $r('app.string.port_forward_status_error_ssh_key_invalid');
    }
    if (errorCode === 'ssh_host_key_changed') {
      return $r('app.string.port_forward_status_error_ssh_host_key_changed');
    }
    if (errorCode === 'listener_failed') {
      return $r('app.string.port_forward_status_error_listener_failed');
    }
    return $r('app.string.port_forward_status_error_generic', errorCode);
  }

  private ruleStatusText(rule: PortForwardRule): ResourceStr {
    if (!rule.enabled) {
      return $r('app.string.port_forward_status_disabled');
    }
    if (!this.vpnConnected) {
      return $r('app.string.port_forward_status_waiting_vpn');
    }
    const st: PortForwardRuleStatus | undefined = this.statusForRule(rule.id);
    if (st === undefined) {
      return $r('app.string.port_forward_status_waiting_vpn');
    }
    if (st.errorCode !== undefined && st.errorCode.length > 0) {
      return this.statusErrorResource(st.errorCode);
    }
    if (st.state === 'listening') {
      return $r('app.string.port_forward_status_listening',
        st.activeConnections, this.formatBytes(st.txBytes), this.formatBytes(st.rxBytes));
    }
    if (st.state === 'error') {
      return this.statusErrorResource(st.errorCode ?? 'error');
    }
    return $r('app.string.port_forward_status_waiting_vpn');
  }

  private ruleStatusColor(rule: PortForwardRule): ResourceColor {
    if (!rule.enabled || !this.vpnConnected) {
      return $r('app.color.status_neutral');
    }
    const st: PortForwardRuleStatus | undefined = this.statusForRule(rule.id);
    if (st?.state === 'error' || (st?.errorCode !== undefined && st.errorCode.length > 0)) {
      return $r('app.color.status_error');
    }
    if (st?.state === 'listening') {
      return $r('app.color.status_success');
    }
    return $r('app.color.status_warning');
  }

  private ruleStatusBackground(rule: PortForwardRule): ResourceColor {
    if (!rule.enabled || !this.vpnConnected) {
      return $r('app.color.badge_background_pending');
    }
    const st: PortForwardRuleStatus | undefined = this.statusForRule(rule.id);
    if (st?.state === 'error' || (st?.errorCode !== undefined && st.errorCode.length > 0)) {
      return $r('app.color.badge_background_error');
    }
    if (st?.state === 'listening') {
      return $r('app.color.badge_background_available');
    }
    return $r('app.color.badge_background_warning');
  }

  private ruleRouteText(rule: PortForwardRule): string {
    if (resolvePortForwardMode(rule.mode) === 'ssh') {
      const userPrefix: string = rule.sshUser !== undefined && rule.sshUser.length > 0 ? `${rule.sshUser}@` : '';
      const sshHost: string = rule.sshHost ?? '';
      const sshPort: number = rule.sshPort !== undefined && rule.sshPort > 0 ?
        rule.sshPort : PORT_FORWARD_DEFAULT_SSH_PORT;
      return `${rule.bindAddr}:${rule.localPort} -> ${userPrefix}${sshHost}:${sshPort} -> ${rule.targetHost}:${rule.targetPort}`;
    }
    return `${rule.bindAddr}:${rule.localPort} -> ${rule.targetHost}:${rule.targetPort}`;
  }

  private localCopyAddress(rule: PortForwardRule): string {
    const host: string = rule.bindAddr === '0.0.0.0' ? '127.0.0.1' : rule.bindAddr;
    return `${host}:${rule.localPort}`;
  }

  @Builder
  private IntroCard() {
    Column({ space: 12 }) {
      Row({ space: 12 }) {
        Stack({ alignContent: Alignment.Center }) {
          SymbolGlyph($r('sys.symbol.link'))
            .fontSize(UiTokens.ICON_LIST_LEADING)
            .fontColor([$r('app.color.emphasize')])
        }
        .width(UiTokens.ICON_LIST_CONTAINER)
        .height(UiTokens.ICON_LIST_CONTAINER)
        .borderRadius(UiTokens.ICON_LIST_CONTAINER_RADIUS)
        .backgroundColor($r('sys.color.comp_background_tertiary'))

        Column({ space: 4 }) {
          Row({ space: 8 }) {
            Text($r('app.string.port_forward_intro_title'))
              .fontSize(UiTokens.BODY_SIZE)
              .fontWeight(FontWeight.Medium)
              .fontColor($r('sys.color.font_primary'))
              .layoutWeight(1)
            if (this.vpnConnected && this.listeningCount() > 0) {
              Text($r('app.string.port_forward_active_summary', this.listeningCount()))
                .fontSize(11)
                .fontWeight(FontWeight.Medium)
                .fontColor($r('app.color.status_success'))
                .padding({ left: 8, right: 8, top: 3, bottom: 3 })
                .backgroundColor($r('app.color.badge_background_available'))
                .borderRadius(10)
            }
          }
          .width('100%')

          Text($r('app.string.port_forward_intro_body'))
            .fontSize(UiTokens.CAPTION_SIZE)
            .lineHeight(18)
            .fontColor($r('sys.color.font_secondary'))
        }
        .alignItems(HorizontalAlign.Start)
        .layoutWeight(1)
      }
      .alignItems(VerticalAlign.Top)
      .width('100%')

      Button($r('app.string.port_forward_add_action'), {
        type: ButtonType.ROUNDED_RECTANGLE,
        stateEffect: true,
        buttonStyle: ButtonStyleMode.EMPHASIZED
      })
        .id('port-forward-add-button')
        .width('100%')
        .height(UiTokens.ACTION_HEIGHT)
        .enabled(!this.busy && this.rules.length < PORT_FORWARD_MAX_RULES)
        .backgroundColor($r('app.color.selection_background'))
        .fontColor($r('app.color.selection_foreground'))
        .onClick(() => this.openAddDialog())
    }
    .width('100%')
    .padding(UiTokens.CARD_PADDING)
    .backgroundColor(this.groupBackground)
    .borderRadius(UiTokens.CARD_RADIUS)
  }

  @Builder
  private EmptyCard() {
    Column({ space: 6 }) {
      Text($r('app.string.port_forward_empty_title'))
        .fontSize(UiTokens.BODY_SIZE)
        .fontWeight(FontWeight.Medium)
        .fontColor($r('sys.color.font_primary'))
      Text($r('app.string.port_forward_empty_body'))
        .fontSize(UiTokens.CAPTION_SIZE)
        .lineHeight(18)
        .fontColor($r('sys.color.font_secondary'))
        .textAlign(TextAlign.Center)
    }
    .width('100%')
    .padding({ left: 20, right: 20, top: 24, bottom: 24 })
    .backgroundColor(this.groupBackground)
    .borderRadius(UiTokens.CARD_RADIUS)
    .alignItems(HorizontalAlign.Center)
  }

  @Builder
  private RuleCard(rule: PortForwardRule) {
    Column({ space: 10 }) {
      Row({ space: 10 }) {
        Column({ space: 4 }) {
          Row({ space: 6 }) {
            if (resolvePortForwardMode(rule.mode) === 'ssh') {
              Text($r('app.string.port_forward_badge_ssh'))
                .fontSize(11)
                .fontWeight(FontWeight.Medium)
                .fontColor($r('app.color.selection_foreground'))
                .padding({ left: 6, right: 6, top: 2, bottom: 2 })
                .backgroundColor($r('app.color.selection_background'))
                .borderRadius(6)
            }
            Text(rule.protocol.toUpperCase())
              .fontSize(11)
              .fontWeight(FontWeight.Medium)
              .fontColor($r('app.color.emphasize'))
              .padding({ left: 6, right: 6, top: 2, bottom: 2 })
              .backgroundColor($r('sys.color.comp_background_tertiary'))
              .borderRadius(6)
            Text(this.ruleTitle(rule))
              .fontSize(UiTokens.BODY_SIZE)
              .fontWeight(FontWeight.Medium)
              .fontColor($r('sys.color.font_primary'))
              .maxLines(1)
              .textOverflow({ overflow: TextOverflow.Ellipsis })
              .layoutWeight(1)
          }
          .width('100%')

          Text(this.ruleRouteText(rule))
            .fontSize(13)
            .fontFamily('monospace')
            .fontColor($r('sys.color.font_secondary'))
            .maxLines(2)
            .textOverflow({ overflow: TextOverflow.Ellipsis })
        }
        .alignItems(HorizontalAlign.Start)
        .layoutWeight(1)

        Toggle({ type: ToggleType.Switch, isOn: rule.enabled })
          .enabled(!this.busy)
          .selectedColor($r('app.color.emphasize'))
          .systemMaterial(LightAppearance.control(this.glowLevel))
          .accessibilityText($r('app.string.port_forward_rule_accessibility', this.ruleTitle(rule)))
          .id('port-forward-toggle-' + rule.id)
          .onChange((value: boolean) => {
            this.toggleRule(rule.id, value);
          })
      }
      .width('100%')

      Row() {
        Text(this.ruleStatusText(rule))
          .fontSize(12)
          .fontWeight(FontWeight.Medium)
          .fontColor(this.ruleStatusColor(rule))
          .padding({ left: 8, right: 8, top: 4, bottom: 4 })
          .backgroundColor(this.ruleStatusBackground(rule))
          .borderRadius(8)
          .constraintSize({ maxWidth: '100%' })
      }
      .width('100%')

      Row({ space: 8 }) {
        Button({ type: ButtonType.ROUNDED_RECTANGLE, stateEffect: true,
          buttonStyle: ButtonStyleMode.NORMAL, controlSize: ControlSize.SMALL }) {
          Row({ space: 4 }) {
            SymbolGlyph($r('sys.symbol.text_clipboard'))
              .fontSize(14)
              .fontColor([$r('sys.color.font_primary')])
            Text($r('app.string.port_forward_copy_action'))
              .fontSize(12)
              .fontColor($r('sys.color.font_primary'))
          }
        }
        .height(32)
        .padding({ left: 10, right: 10 })
        .backgroundColor($r('sys.color.comp_background_tertiary'))
        .id('port-forward-copy-' + rule.id)
        .onClick(() => {
          this.onCopyAddress(this.localCopyAddress(rule));
        })

        Button({ type: ButtonType.ROUNDED_RECTANGLE, stateEffect: true,
          buttonStyle: ButtonStyleMode.NORMAL, controlSize: ControlSize.SMALL }) {
          Row({ space: 4 }) {
            SymbolGlyph($r('sys.symbol.square_and_pencil'))
              .fontSize(14)
              .fontColor([$r('sys.color.font_primary')])
            Text($r('app.string.port_forward_edit_action'))
              .fontSize(12)
              .fontColor($r('sys.color.font_primary'))
          }
        }
        .height(32)
        .padding({ left: 10, right: 10 })
        .backgroundColor($r('sys.color.comp_background_tertiary'))
        .id('port-forward-edit-' + rule.id)
        .onClick(() => {
          this.openEditDialog(rule);
        })

        Blank()

        Button({ type: ButtonType.ROUNDED_RECTANGLE, stateEffect: true,
          buttonStyle: ButtonStyleMode.TEXTUAL, controlSize: ControlSize.SMALL }) {
          Row({ space: 4 }) {
            SymbolGlyph($r('sys.symbol.trash'))
              .fontSize(14)
              .fontColor([$r('app.color.account_action_destructive')])
            Text($r('app.string.port_forward_delete_action'))
              .fontSize(12)
              .fontColor($r('app.color.account_action_destructive'))
          }
        }
        .height(32)
        .padding({ left: 8, right: 8 })
        .id('port-forward-delete-' + rule.id)
        .onClick(() => {
          this.confirmDeleteRule(rule);
        })
      }
      .width('100%')
    }
    .width('100%')
    .padding(UiTokens.CARD_PADDING)
    .backgroundColor(this.groupBackground)
    .borderRadius(UiTokens.CARD_RADIUS)
  }

  build() {
    Scroll(this.contentScroller) {
      Column({ space: UiTokens.GROUP_GAP }) {
        this.IntroCard()

        if (this.bannerErrorResource() !== undefined) {
          Column() {
            Text(this.bannerErrorResource() as Resource)
              .fontSize(UiTokens.CAPTION_SIZE)
              .fontColor($r('app.color.status_error'))
              .width('100%')
          }
          .width('100%')
          .padding(12)
          .backgroundColor(this.groupBackground)
          .borderRadius(UiTokens.INSET_RADIUS)
        }

        if (this.rules.length === 0) {
          this.EmptyCard()
        } else {
          ForEach(this.rules, (rule: PortForwardRule) => {
            this.RuleCard(rule)
          }, (rule: PortForwardRule) => this.ruleForEachKey(rule))
        }
      }
      .width('100%')
      .constraintSize({ maxWidth: ResponsiveLayout.SETTINGS_CONTENT_MAX_WIDTH })
      .padding({ left: this.contentMargin, right: this.contentMargin, top: 8, bottom: this.bottomInset })
      .justifyContent(FlexAlign.Start)
    }
    .width('100%')
    .height('100%')
    .backgroundColor(this.canvasBackground)
    .edgeEffect(EdgeEffect.Spring)
    .scrollBar(BarState.Auto)
    .align(Alignment.Top)
    .id('port-forward-settings')
  }
}
