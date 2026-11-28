import { connection } from '@kit.NetworkKit';

export interface PhysicalDnsSnapshot {
  networkId: number;
  resolvers: string[];
}

// getDefaultNet explicitly excludes VPN networks. Never read the VPN link's
// resolver list as the base for Quad100, which would create a forwarding loop.
export class PhysicalDnsService {
  static async read(): Promise<PhysicalDnsSnapshot> {
    const before: connection.NetHandle = await connection.getDefaultNet();
    if (before.netId === 0) throw new Error('Physical DNS network unavailable');
    const properties: connection.ConnectionProperties = await connection.getConnectionProperties(before);
    const after: connection.NetHandle = await connection.getDefaultNet();
    if (before.netId !== after.netId) throw new Error('Physical DNS network changed');
    const resolvers: string[] = [];
    for (const address of properties.dnses ?? []) {
      const raw: string = address.address;
      if (typeof raw !== 'string') continue;
      const value: string = raw.trim();
      if (value.length === 0 || value.length > 128 || !PhysicalDnsService.isUsableResolver(value)) continue;
      if (!resolvers.includes(value)) resolvers.push(value);
    }
    if (resolvers.length > 64) throw new Error('Physical DNS resolvers unavailable');
    return { networkId: before.netId, resolvers: resolvers };
  }

  private static isUsableResolver(value: string): boolean {
    if (PhysicalDnsService.isIPv4(value)) {
      return PhysicalDnsService.isUsableIPv4(value);
    }
    const percentIndex: number = value.indexOf('%');
    const ipPart: string = percentIndex >= 0 ? value.substring(0, percentIndex) : value;
    const zonePart: string = percentIndex >= 0 ? value.substring(percentIndex + 1) : '';
    if (percentIndex >= 0) {
      if (zonePart.length === 0 || !/^[A-Za-z0-9._-]+$/.test(zonePart)) {
        return false;
      }
    }
    const groups: number[] | undefined = PhysicalDnsService.ipv6Groups(ipPart);
    if (groups === undefined) {
      return false;
    }
    const isUnspecified: boolean = groups.every((group: number) => group === 0);
    const isLoopback: boolean = groups.slice(0, 7).every((group: number) => group === 0) && groups[7] === 1;
    const isMulticast: boolean = (groups[0] & 0xff00) === 0xff00;
    const isQuad100: boolean = groups[0] === 0xfd7a && groups[1] === 0x115c && groups[2] === 0xa1e0 &&
      groups[3] === 0 && groups[4] === 0 && groups[5] === 0 && groups[6] === 0 && groups[7] === 0x53;
    if (isUnspecified || isLoopback || isMulticast || isQuad100) {
      return false;
    }
    const isIPv4Mapped: boolean = groups.slice(0, 5).every((group: number) => group === 0) && groups[5] === 0xffff;
    if (isIPv4Mapped) {
      const mappedIPv4: string = `${(groups[6] >> 8) & 0xff}.${groups[6] & 0xff}.${(groups[7] >> 8) & 0xff}.${groups[7] & 0xff}`;
      return PhysicalDnsService.isUsableIPv4(mappedIPv4);
    }
    const isLinkLocal: boolean = (groups[0] & 0xffc0) === 0xfe80;
    if (isLinkLocal && percentIndex < 0) {
      return false;
    }
    return true;
  }

  private static isUsableIPv4(value: string): boolean {
    const octets: number[] = value.split('.').map((part: string) => Number(part));
    if (octets.length !== 4) {
      return false;
    }
    return octets[0] !== 0 && octets[0] !== 127 && octets[0] < 224 && value !== '100.100.100.100';
  }

  private static isIPv4(value: string): boolean {
    const parts: string[] = value.split('.');
    if (parts.length !== 4) {
      return false;
    }
    for (const part of parts) {
      if (part.length === 0 || part.length > 3) {
        return false;
      }
      for (let index: number = 0; index < part.length; index++) {
        const code: number = part.charCodeAt(index);
        if (code < 48 || code > 57) {
          return false;
        }
      }
      if (part.length > 1 && part.charCodeAt(0) === 48) {
        return false;
      }
      const octet: number = Number(part);
      if (octet > 255) {
        return false;
      }
    }
    return true;
  }

  private static ipv6Groups(raw: string): number[] | undefined {
    let value: string = raw.toLowerCase();
    if (!value.includes(':') || /[^0-9a-f:.]/.test(value)) {
      return undefined;
    }
    if (value.includes('.')) {
      const split: number = value.lastIndexOf(':');
      const tail: string = value.substring(split + 1);
      if (!PhysicalDnsService.isIPv4(tail)) {
        return undefined;
      }
      const bytes: number[] = tail.split('.').map((part: string) => Number(part));
      value = value.substring(0, split + 1) + ((bytes[0] << 8) | bytes[1]).toString(16) +
        ':' + ((bytes[2] << 8) | bytes[3]).toString(16);
    }
    const halves: string[] = value.split('::');
    if (halves.length > 2) {
      return undefined;
    }
    const left: string[] = halves[0].length > 0 ? halves[0].split(':') : [];
    const right: string[] = halves.length === 2 && halves[1].length > 0 ? halves[1].split(':') : [];
    if (![...left, ...right].every((part: string) => /^[0-9a-f]{1,4}$/.test(part))) {
      return undefined;
    }
    const count: number = left.length + right.length;
    if ((halves.length === 1 && count !== 8) || (halves.length === 2 && count >= 8)) {
      return undefined;
    }
    const zeros: number[] = [];
    for (let i: number = count; i < 8; i++) {
      zeros.push(0);
    }
    return [...left.map((part: string) => parseInt(part, 16)), ...zeros,
      ...right.map((part: string) => parseInt(part, 16))];
  }
}
