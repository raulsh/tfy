import { App, Form, Input, Modal, Segmented, Select } from "antd";
import { useEffect } from "react";
import { useNavigate } from "react-router-dom";
import { useScope } from "@/app/scope";
import { IssuePicker, kindFromLabels } from "@/features/projects/components/IssuePicker";
import { useProjects } from "@/features/projects/hooks";
import { type NewUnit, useCreateUnit } from "../hooks";
import { RunOverridesField } from "./RunOverrides";

// A developer's feature or bugfix: it skips intake and goes straight to
// definition. defaults prefill the form, e.g. a change to the conventions.
export function NewUnitModal({
	open,
	onClose,
	defaults,
	title = "New unit",
}: {
	open: boolean;
	onClose: () => void;
	defaults?: Partial<NewUnit>;
	title?: string;
}) {
	const [form] = Form.useForm<NewUnit>();
	const { data: projects } = useProjects();
	const { projectId } = useScope();
	const create = useCreateUnit();
	const projectIdValue = Form.useWatch("project_id", form);
	const navigate = useNavigate();
	const { message } = App.useApp();

	useEffect(() => {
		if (open) {
			form.resetFields();
			form.setFieldsValue({ project_id: projectId ?? projects?.[0]?.id, kind: "feature", ...defaults });
		}
	}, [open, form, projectId, projects, defaults]);

	return (
		<Modal
			title={title}
			open={open}
			onCancel={onClose}
			okText="Create and start defining"
			confirmLoading={create.isPending}
			onOk={() => form.submit()}
			width={620}
			destroyOnHidden
		>
			<p className="muted" style={{ marginTop: 0 }}>
				Describe what you want. The agent drafts the requirement first; nothing touches code until you approve a spec.
			</p>
			<Form<NewUnit>
				form={form}
				layout="vertical"
				requiredMark={false}
				onFinish={(v) =>
					create.mutate(v, {
						onSuccess: (u) => {
							onClose();
							navigate(`/units/${u.id}`);
						},
						onError: (e) => message.error(e.message),
					})
				}
			>
				<Form.Item name="project_id" label="Project" rules={[{ required: true, message: "Pick a project" }]}>
					<Select
						placeholder="Project"
						options={(projects ?? []).map((p) => ({ value: p.id, label: p.name }))}
						notFoundContent="Create a project first"
					/>
				</Form.Item>
				<Form.Item
					name="issue"
					label="GitHub issue"
					extra="Optional. The agent reads the issue, the title and kind come from it, and merging the pull requests closes it."
				>
					<IssuePicker
						projectId={projectIdValue}
						onPick={(o) => {
							if (!form.getFieldValue("title")) form.setFieldsValue({ title: o.title });
							form.setFieldsValue({ kind: kindFromLabels(o.labels) });
						}}
					/>
				</Form.Item>
				<Form.Item name="kind" label="Kind">
					<Segmented
						options={[
							{ value: "feature", label: "Feature" },
							{ value: "bugfix", label: "Bug fix" },
							{ value: "improvement", label: "Improvement" },
							{ value: "chore", label: "Chore" },
						]}
					/>
				</Form.Item>
				<Form.Item
					name="title"
					label="Title"
					dependencies={["issue"]}
					rules={[({ getFieldValue }) => ({ required: !getFieldValue("issue"), message: "Give it a title" })]}
				>
					<Input placeholder="e.g. /health returns 200 even when the database is down" maxLength={140} />
				</Form.Item>
				<Form.Item name="description" label="Description">
					<Input.TextArea
						autoSize={{ minRows: 5, maxRows: 14 }}
						placeholder="What is wrong or missing, who is affected, anything the agent should know."
					/>
				</Form.Item>
				<RunOverridesField projectId={projectIdValue} />
			</Form>
		</Modal>
	);
}
