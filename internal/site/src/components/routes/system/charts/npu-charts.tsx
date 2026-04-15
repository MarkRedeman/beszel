import { t } from "@lingui/core/macro"
import AreaChartDefault from "@/components/charts/area-chart"
import { Unit } from "@/lib/enums"
import { cn, decimalString, formatBytes, toFixedFloat } from "@/lib/utils"
import type { ChartData, NPUData } from "@/types"
import { ChartCard } from "../chart-card"

/** NPU detail grid (per-NPU usage/memory charts) — rendered outside the main 2-col grid */
export function NpuDetailCharts({
	chartData,
	grid,
	dataEmpty,
	lastNpus,
}: {
	chartData: ChartData
	grid: boolean
	dataEmpty: boolean
	lastNpus: Record<string, NPUData>
}) {
	return (
		<div className="grid xl:grid-cols-2 gap-4">
			{Object.keys(lastNpus).map((id) => {
				const npu = lastNpus[id] as NPUData
				return (
					<div key={id} className="contents">
						<ChartCard
							className={cn(grid && "!col-span-1")}
							empty={dataEmpty}
							grid={grid}
							title={`${npu.n} ${t`Usage`}`}
							description={t`Average utilization of ${npu.n}`}
						>
							<AreaChartDefault
								chartData={chartData}
								dataPoints={[
									{
										label: t`Usage`,
										dataKey: ({ stats }) => stats?.npu?.[id]?.u ?? 0,
										color: 1,
										opacity: 0.35,
									},
								]}
								tickFormatter={(val) => `${toFixedFloat(val, 2)}%`}
								contentFormatter={({ value }) => `${decimalString(value)}%`}
							/>
						</ChartCard>

						{(npu.mt ?? 0) > 0 && (
							<ChartCard
								empty={dataEmpty}
								grid={grid}
								title={`${npu.n} ${t`Memory`}`}
								description={t`Precise utilization at the recorded time`}
							>
								<AreaChartDefault
									chartData={chartData}
									dataPoints={[
										{
											label: t`Usage`,
											dataKey: ({ stats }) => stats?.npu?.[id]?.mu ?? 0,
											color: 2,
											opacity: 0.25,
										},
									]}
									max={npu.mt}
									tickFormatter={(val) => {
										const { value, unit } = formatBytes(val, false, Unit.Bytes, true)
										return `${toFixedFloat(value, value >= 10 ? 0 : 1)} ${unit}`
									}}
									contentFormatter={({ value }) => {
										const { value: convertedValue, unit } = formatBytes(value, false, Unit.Bytes, true)
										return `${decimalString(convertedValue)} ${unit}`
									}}
								/>
							</ChartCard>
						)}
					</div>
				)
			})}
		</div>
	)
}
