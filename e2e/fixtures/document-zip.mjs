import { crc32, deflateRawSync } from "node:zlib";
export function documentZip(
  parts,
  compress = (key) => /\.(bmp|bin)$/.test(key),
) {
  const local = [],
    central = [];
  let offset = 0;
  for (const [name, content] of Object.entries(parts)) {
    const label = Buffer.from(name),
      data = Buffer.from(content),
      stored = compress(name) ? deflateRawSync(data) : data;
    const h = Buffer.alloc(30),
      d = Buffer.alloc(46);
    h.writeUInt32LE(0x04034b50);
    h.writeUInt16LE(20, 4);
    h.writeUInt16LE(0x800, 6);
    h.writeUInt16LE(stored === data ? 0 : 8, 8);
    h.writeUInt32LE(crc32(data), 14);
    h.writeUInt32LE(stored.length, 18);
    h.writeUInt32LE(data.length, 22);
    h.writeUInt16LE(label.length, 26);
    d.writeUInt32LE(0x02014b50);
    d.writeUInt16LE(20, 4);
    h.copy(d, 6, 4, 30);
    d.writeUInt32LE(offset, 42);
    local.push(h, label, stored);
    central.push(d, label);
    offset += h.length + label.length + stored.length;
  }
  const directory = Buffer.concat(central),
    end = Buffer.alloc(22),
    count = central.length / 2;
  end.writeUInt32LE(0x06054b50);
  end.writeUInt16LE(count, 8);
  end.writeUInt16LE(count, 10);
  end.writeUInt32LE(directory.length, 12);
  end.writeUInt32LE(offset, 16);
  return Buffer.concat([...local, directory, end]);
}
