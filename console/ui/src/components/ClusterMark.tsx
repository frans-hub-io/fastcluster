const INK: [number, number][] = [
  [0, 0],
  [60, 0],
  [0, 60],
];

/** The FastCluster mark on the brand's 5×5 grid, kept here until the platform brand has it. */
export function ClusterMark({ size = 26 }: { size?: number }) {
  return (
    <svg className="fc-mark" viewBox="0 0 100 100" width={size} height={size} aria-hidden focusable="false">
      {INK.map(([x, y]) => (
        <rect key={`${String(x)}-${String(y)}`} className="fc-mark-ink" x={x} y={y} width={40} height={40} />
      ))}
      <rect className="fc-mark-socket" x={60} y={60} width={20} height={20} />
    </svg>
  );
}
