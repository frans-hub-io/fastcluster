const INK: [number, number][] = [
  [0, 0],
  [60, 0],
  [0, 60],
];
const SOCKET = '#FF79D1';

/** The product mark on the brand's 5×5 grid. `ProductMark` of the shell replaces it when the pinned platform has FastCluster. */
export function ClusterMark({ size = 26 }: { size?: number }) {
  return (
    <svg viewBox="0 0 100 100" width={size} height={size} fill="currentColor" aria-hidden focusable="false">
      {INK.map(([x, y]) => (
        <rect key={`${String(x)}-${String(y)}`} x={x} y={y} width={40} height={40} />
      ))}
      <rect x={60} y={60} width={20} height={20} fill={SOCKET} />
    </svg>
  );
}
