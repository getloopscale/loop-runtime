// What k6 0.52 puts in a script's global scope beyond what @types/k6 0.52
// declares to a type check that runs outside k6: open() in the init context,
// and console.
declare function open(path: string, mode: 'b'): ArrayBuffer;
declare function open(path: string): string;
declare const console: {
  log(...args: unknown[]): void;
  info(...args: unknown[]): void;
  warn(...args: unknown[]): void;
  error(...args: unknown[]): void;
  debug(...args: unknown[]): void;
};
