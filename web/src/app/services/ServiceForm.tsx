import React from 'react'
import Grid from '@mui/material/Grid'
import TextField from '@mui/material/TextField'
import Typography from '@mui/material/Typography'
import FormControlLabel from '@mui/material/FormControlLabel'
import Switch from '@mui/material/Switch'
import { EscalationPolicySelect } from '../selection/EscalationPolicySelect'
import DestinationField from '../selection/DestinationField'
import { FormContainer, FormField } from '../forms'
import { useConfigValue } from '../util/RequireConfig'
import { Label, StringMap } from '../../schema'
import { InputAdornment } from '@mui/material'

const MaxDetailsLength = 6 * 1024 // 6KiB
const SlackChannelDestType = 'builtin-slack-channel'

export interface Value {
  name: string
  description: string
  escalationPolicyID?: string
  labels: Label[]
  notifySlackChannelID?: string
}

interface ServiceFormProps {
  value: Value

  nameError?: string
  descError?: string
  epError?: string

  labelErrorKey?: string
  labelErrorMsg?: string

  notifyDestErrors?: Readonly<Record<string, string>>

  onChange: (val: Value) => void

  disabled?: boolean

  epRequired?: boolean

  /** When true, render the Slack notify destination section. */
  showNotifyDest?: boolean
}

export default function ServiceForm(props: ServiceFormProps): JSX.Element {
  const {
    epRequired,
    nameError,
    descError,
    epError,
    labelErrorKey,
    labelErrorMsg,
    notifyDestErrors,
    showNotifyDest,
    ...containerProps
  } = props

  const formErrs = [
    { field: 'name', message: nameError },
    { field: 'description', message: descError },
    {
      field: 'escalationPolicyID',
      message: epError,
    },
    {
      field: 'label_' + labelErrorKey,
      message: labelErrorMsg,
    },
  ].filter((e) => e.message)

  const [reqLabels] = useConfigValue('Services.RequiredLabels') as [string[]]

  return (
    <FormContainer
      {...containerProps}
      errors={formErrs}
      optionalLabels={epRequired}
    >
      <Grid container spacing={2}>
        <Grid item xs={12}>
          <FormField
            fullWidth
            label='Name'
            name='name'
            required
            component={TextField}
          />
        </Grid>
        <Grid item xs={12}>
          <FormField
            fullWidth
            label='Description'
            name='description'
            multiline
            rows={4}
            component={TextField}
            charCount={MaxDetailsLength}
            hint='Markdown Supported'
          />
        </Grid>
        <Grid item xs={12}>
          <FormField
            fullWidth
            label='Escalation Policy'
            name='escalation-policy'
            fieldName='escalationPolicyID'
            required={epRequired}
            component={EscalationPolicySelect}
          />
        </Grid>
        {showNotifyDest && (
          <Grid item xs={12}>
            <Typography variant='subtitle1' sx={{ mb: 1 }}>
              Slack Channel Notification
            </Typography>
            <Typography
              variant='caption'
              color='text.secondary'
              sx={{ display: 'block', mb: 1 }}
            >
              When set, GoAlert will post a formatted alert to this channel
              whenever an alert is created on this service. Acknowledge / Close
              / Escalate buttons will be available directly in Slack.
            </Typography>
            <FormControlLabel
              control={
                <Switch
                  checked={!!props.value.notifySlackChannelID}
                  disabled={props.disabled}
                  onChange={(_, checked) =>
                    props.onChange({
                      ...props.value,
                      notifySlackChannelID: checked ? '' : undefined,
                    })
                  }
                />
              }
              label='Enable'
            />
            {props.value.notifySlackChannelID !== undefined && (
              <DestinationField
                value={
                  {
                    slack_channel_id: props.value.notifySlackChannelID,
                  } as StringMap
                }
                destType={SlackChannelDestType}
                disabled={props.disabled}
                fieldErrors={notifyDestErrors}
                onChange={(vals) =>
                  props.onChange({
                    ...props.value,
                    notifySlackChannelID:
                      (vals as StringMap).slack_channel_id || '',
                  })
                }
              />
            )}
          </Grid>
        )}
        {reqLabels &&
          reqLabels.map((labelName: string, idx: number) => (
            <Grid item xs={12} key={labelName}>
              <FormField
                fullWidth
                name={labelName}
                required={!epRequired} // optional when editing
                component={TextField}
                fieldName='labels'
                errorName={'label_' + labelName}
                label={
                  reqLabels.length === 1
                    ? 'Service Label'
                    : reqLabels.length > 1 && idx === 0
                      ? 'Service Labels'
                      : ''
                }
                InputProps={{
                  startAdornment: (
                    <InputAdornment position='start'>
                      {labelName}:
                    </InputAdornment>
                  ),
                }}
                mapOnChangeValue={(newVal: string, value: Value) => {
                  return [
                    ...value.labels.filter((l) => l.key !== labelName),
                    {
                      key: labelName,
                      value: newVal,
                    },
                  ]
                }}
                mapValue={(labels: Label[]) =>
                  labels.find((l) => l.key === labelName)?.value || ''
                }
              />
            </Grid>
          ))}
      </Grid>
    </FormContainer>
  )
}
